package daemon

import (
	"context"
	"slices"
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

// A replacement can choose a different card or engine. Record them before
// launch, retaining the original timestamp and every unvisited worker.
func (d *Daemon) bindGPUReplacement(state *PersistedState, index int, cr *runtime.ContainerRuntime) error {
	task := state.Tasks[index]
	owner := cr.EngineID()
	task.GPUEngine, task.GPUDeviceID = &owner, cr.GPUDeviceID(task.WorkUnitID)
	task.ContainerID, task.GPUContainerStopped = "", false
	snapshot := *state
	snapshot.Tasks = slices.Clone(state.Tasks)
	snapshot.Tasks[index] = task
	snapshot.Tasks = d.withGPURetirements(snapshot.Tasks)
	if err := saveActiveState(d.cfg.DataDir, &snapshot); err != nil {
		return err
	}
	state.Tasks[index] = task
	return nil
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
		if err := retireArtifactProcess(ctx, pt, pt.RetireGPU.SavedAt); err != nil {
			d.logger.Warn("cannot confirm saved GPU worker stopped", "work_unit_id", pt.WorkUnitID, "error", err)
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
	pending := d.pendingGPURetirements()
	handled := make(map[string]bool, len(pending))
	changed := false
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
