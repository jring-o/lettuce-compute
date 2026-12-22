package daemon

import (
	"context"
	"time"

	"github.com/lettuce-compute/volunteer-cli/internal/runtime"
)

const missingGPURequirements = "saved GPU task lacks its original device requirements"

type gpuRetirement struct {
	SavedAt time.Time `json:"saved_at"`
	Dropped bool      `json:"dropped,omitempty"` // denied start or already handled by slot result
}

func (d *Daemon) keepGPUWorker(pt PersistedTask) {
	d.gpuRecoveryMu.Lock()
	defer d.gpuRecoveryMu.Unlock()
	if d.retiringGPUs == nil {
		d.retiringGPUs = make(map[string]PersistedTask)
	}
	d.retiringGPUs[pt.WorkUnitID] = pt
}

func (d *Daemon) retiringGPU(unit string) bool {
	d.gpuRecoveryMu.Lock()
	defer d.gpuRecoveryMu.Unlock()
	_, ok := d.retiringGPUs[unit]
	return ok
}

func (d *Daemon) keepFailedGPUAdoption(pt PersistedTask, savedAt time.Time, cr *runtime.ContainerRuntime) {
	owner := cr.EngineID()
	pt.GPUEngine = &owner
	pt.RetireGPU = &gpuRetirement{SavedAt: savedAt}
	// The engine may have stopped answering between the startup
	// inventory and adoption. Keep the last known device in that case.
	d.gpuReservations.HoldForRecovery(pt.WorkUnitID, pt.GPUDeviceID)
	pt.GPUDeviceID, _ = d.gpuReservations.PendingGPUCleanup(pt.WorkUnitID)
	d.keepGPUWorker(pt)
}

// savedWorker identifies a native process that an earlier session started,
// so that it can be verified again before any signal reaches it. Process,
// once the worker has been resumed, is the only way its slot reaches it.
type savedWorker struct {
	Task    PersistedTask
	SavedAt time.Time
	Process *savedProcess
}

// beginRecovery keeps the saved tasks in every snapshot, with the saved
// file's timestamp, until each is resumed in a slot or recovery ends. A
// replacement worker can choose a new card or engine; the snapshot taken
// before its launch must still name every worker not yet visited.
func (d *Daemon) beginRecovery(state *PersistedState) {
	d.gpuRecoveryMu.Lock()
	defer d.gpuRecoveryMu.Unlock()
	d.recovering = make(map[string]PersistedTask, len(state.Tasks))
	for _, pt := range state.Tasks {
		d.recovering[pt.WorkUnitID] = pt
	}
	d.recoveringSince = state.SavedAt
}

// recovered drops a saved task that now has a slot of its own.
func (d *Daemon) recovered(unit string) {
	d.gpuRecoveryMu.Lock()
	defer d.gpuRecoveryMu.Unlock()
	delete(d.recovering, unit)
}

func (d *Daemon) endRecovery() {
	d.gpuRecoveryMu.Lock()
	defer d.gpuRecoveryMu.Unlock()
	d.recovering = nil
}

// savedSnapshot is what a save writes: the active slots, every pending GPU
// cleanup in place of an active copy of the same unit, and during recovery
// the saved tasks that neither accounts for yet.
func (d *Daemon) savedSnapshot(active []PersistedTask) ([]PersistedTask, time.Time) {
	tasks := d.withGPURetirements(active)
	d.gpuRecoveryMu.Lock()
	defer d.gpuRecoveryMu.Unlock()
	if d.recovering == nil {
		return tasks, time.Now().UTC()
	}
	listed := make(map[string]bool, len(tasks))
	for _, pt := range tasks {
		listed[pt.WorkUnitID] = true
	}
	for unit, pt := range d.recovering {
		if !listed[unit] {
			tasks = append(tasks, pt)
		}
	}
	return tasks, d.recoveringSince
}

// strandedListTimeout bounds the engine's answer to the search below, as
// retryGPUCleanup bounds each cleanup pass. An engine that does not answer
// in time is asked again every strandedSearchInterval, so that a hung
// engine does not hold up every pass of the coordinator.
const (
	strandedListTimeout    = 2 * time.Second
	strandedSearchInterval = 30 * time.Second
)

// registeredContainerRuntime is the container runtime in service, or nil.
func (d *Daemon) registeredContainerRuntime() *runtime.ContainerRuntime {
	if d.runtimeRegistry == nil {
		return nil
	}
	cr, _ := d.runtimeRegistry.GetRuntime(runtime.RuntimeContainer).(*runtime.ContainerRuntime)
	return cr
}

// protectStrandedGPUContainers reserves the card of every container of cr
// that was given a GPU, may still be running, and belongs to no unit in
// known. Each becomes a pending cleanup, saved with the others, that ends
// only when its engine confirms the container is gone. If the engine does
// not list its containers in time, the search is repeated on later cleanup
// passes.
func (d *Daemon) protectStrandedGPUContainers(ctx context.Context, cr *runtime.ContainerRuntime, known map[string]bool) bool {
	if cr == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, strandedListTimeout)
	defer cancel()
	workers, err := cr.StrandedGPUContainers(ctx, known)
	if err != nil {
		log := d.logger.Warn
		if d.unlistedGPUContainers.Swap(true) {
			log = d.logger.Debug // retried every pass; said once
		}
		log("cannot list containers to find GPU workers no saved task names; will retry", "error", err)
		return false
	}
	d.unlistedGPUContainers.Store(false)
	owner := cr.EngineID()
	for _, w := range workers {
		d.logger.Warn("found a running GPU container that no saved task names; keeping its GPU until it is removed",
			"work_unit_id", w.WorkUnitID, "container", w.ContainerID)
		engine := owner
		d.gpuReservations.HoldForRecovery(w.WorkUnitID, w.DeviceID)
		d.keepGPUWorker(PersistedTask{
			WorkUnitID: w.WorkUnitID, LeafID: w.LeafID, RuntimeName: runtime.RuntimeContainer,
			WorkDir: w.WorkDir, ContainerID: w.ContainerID, GPUDeviceID: w.DeviceID, GPUEngine: &engine,
			ExecutionSpec: runtime.ExecutionSpec{GPURequired: true},
			// No saved task means no reservation this client can return.
			RetireGPU: &gpuRetirement{SavedAt: time.Now(), Dropped: true},
		})
	}
	return len(workers) > 0
}

// Establish a hold before any restored slot can select a device. Only
// an empty listing or a previously confirmed stop permits a fresh run.
func (d *Daemon) protectGPUContainer(ctx context.Context, pt *PersistedTask) bool {
	cr := d.savedGPUEngine(ctx, *pt)
	if cr == nil {
		return false
	}
	container, device, present, err := cr.SavedGPUWorker(ctx, pt.WorkUnitID)
	if err != nil {
		return false
	}
	owner := cr.EngineID()
	pt.GPUEngine, pt.GPUDeviceID = &owner, device
	// An absent or mismatched ID, or a set of twins, cannot be adopted.
	// RestoreContainer with no ID requires removal of every owned worker.
	if pt.GPUContainerStopped || container != pt.ContainerID {
		pt.ContainerID = ""
	}
	pt.GPUContainerStopped = !present
	if present {
		d.gpuReservations.HoldForRecovery(pt.WorkUnitID, device)
	}
	return true
}

// A shutdown snapshot can race the final slot cleanup. The cleanup record
// takes precedence over a copy of the same task that still looks runnable.
func (d *Daemon) withGPURetirements(tasks []PersistedTask) []PersistedTask {
	d.gpuRecoveryMu.Lock()
	defer d.gpuRecoveryMu.Unlock()
	if len(d.retiringGPUs) == 0 {
		return tasks
	}
	out := tasks[:0]
	for _, pt := range tasks {
		if _, retiring := d.retiringGPUs[pt.WorkUnitID]; !retiring {
			out = append(out, pt)
		}
	}
	for _, pt := range d.retiringGPUs {
		out = append(out, pt)
	}
	return out
}

// Only the engine that ran the worker can confirm its disappearance.
// Older snapshots must match an owned container on that engine.
func (d *Daemon) savedGPUEngine(ctx context.Context, pt PersistedTask) *runtime.ContainerRuntime {
	if d.runtimeRegistry == nil {
		return nil
	}
	cr, _ := d.runtimeRegistry.GetRuntime(runtime.RuntimeContainer).(*runtime.ContainerRuntime)
	if cr == nil {
		return nil
	}
	if pt.GPUContainerStopped && pt.RetireGPU == nil {
		return cr
	}
	if pt.GPUEngine != nil {
		if *pt.GPUEngine != cr.EngineID() {
			return nil
		}
	} else if !cr.OwnsSavedContainer(ctx, pt.WorkUnitID, pt.ContainerID) {
		return nil
	}
	return cr
}

// A saved container may have started between the last snapshot and a
// crash, before the daemon recorded its ID. Find it by ownership labels.
// Never wake a worker to find out whether it can run on this machine.
func (d *Daemon) retireSavedGPU(ctx context.Context, pt PersistedTask, savedAt time.Time, conn *ServerConnection) bool {
	if pt.RetireGPU == nil {
		pt.RetireGPU = &gpuRetirement{SavedAt: savedAt}
	}
	d.gpuReservations.HoldForRecovery(pt.WorkUnitID, pt.GPUDeviceID)
	stopped := true
	if pt.PID > 0 && isProcessAliveFunc(pt.PID) {
		// Only a verified worker is signalled. One whose identity cannot be
		// confirmed keeps its card until its PID is free or held by a
		// process that started at another time.
		if err := retireArtifactProcess(ctx, pt, pt.RetireGPU.SavedAt); err != nil {
			log := d.logger.Warn
			if d.retiringGPU(pt.WorkUnitID) {
				log = d.logger.Debug // retried every pass; said once
			}
			log("cannot confirm saved GPU worker stopped; its GPU stays reserved", "work_unit_id", pt.WorkUnitID, "pid", pt.PID, "error", err)
			stopped = false
		}
	}
	changed := false
	if stopped && (pt.ContainerID != "" || persistedRuntime(pt.RuntimeName) == runtime.RuntimeContainer) {
		stopped = false
		if cr := d.savedGPUEngine(ctx, pt); cr != nil {
			if pt.GPUEngine == nil {
				owner := cr.EngineID()
				pt.GPUEngine = &owner
				changed = true
			}
			stopped = cr.DiscardResumedUnit(ctx, pt.WorkUnitID)
			if device, pending := d.gpuReservations.PendingGPUCleanup(pt.WorkUnitID); pending && device != pt.GPUDeviceID {
				pt.GPUDeviceID = device
				changed = true
			}
		}
	}
	if !stopped {
		d.keepGPUWorker(pt)
		return changed
	}
	d.gpuReservations.ReleaseAfterRecovery(pt.WorkUnitID)
	if !pt.RetireGPU.Dropped {
		d.abandonUnit(&runtime.WorkUnit{ID: pt.WorkUnitID}, conn, "cannot safely resume saved GPU task")
	}
	d.gpuRecoveryMu.Lock()
	delete(d.retiringGPUs, pt.WorkUnitID)
	d.gpuRecoveryMu.Unlock()
	return true
}

func (d *Daemon) pendingGPURetirements() []PersistedTask {
	return d.withGPURetirements(nil)
}

// Called by the coordinator. Bound the engine work on each pass and
// persist progress so a second restart cannot resurrect a retired task.
func (d *Daemon) retryGPUCleanup(ctx context.Context) {
	if d.runtimeRegistry == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	changed := false
	if now := time.Now().UnixNano(); d.unlistedGPUContainers.Load() && now >= d.nextStrandedSearch.Load() &&
		d.slotManager != nil && d.prefetchQueue != nil {
		d.nextStrandedSearch.Store(now + int64(strandedSearchInterval))
		changed = d.protectStrandedGPUContainers(ctx, d.registeredContainerRuntime(), d.ownedWorkUnitIDs())
	}
	pending := d.pendingGPURetirements()
	handled := make(map[string]bool, len(pending))
	for _, pt := range pending {
		if ctx.Err() != nil {
			break
		}
		handled[pt.WorkUnitID] = true
		var conn *ServerConnection
		if d.multiClient != nil {
			for _, srv := range d.multiClient.Servers() {
				if srv.Config.GRPCAddress == pt.ServerGRPCAddress {
					conn = srv
					break
				}
			}
		}
		if d.retireSavedGPU(ctx, pt, time.Time{}, conn) {
			changed = true
		}
	}
	if changed {
		d.persistActiveTasks()
	}
	if cr, ok := d.runtimeRegistry.GetRuntime(runtime.RuntimeContainer).(*runtime.ContainerRuntime); ok && cr != nil {
		cr.ReconcileGPUCleanup(ctx, handled)
	}
}
