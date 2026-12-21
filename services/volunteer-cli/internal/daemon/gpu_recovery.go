package daemon

import (
	"context"
	"time"

	"github.com/lettuce-compute/volunteer-cli/internal/runtime"
)

const missingGPURequirements = "saved GPU task lacks its original device requirements"

type gpuRetirement struct {
	SavedAt time.Time `json:"saved_at"`
	Dropped bool      `json:"dropped,omitempty"` // head already denied StartWork
}

func (d *Daemon) keepGPUWorker(pt PersistedTask) {
	d.gpuRecoveryMu.Lock()
	defer d.gpuRecoveryMu.Unlock()
	if d.retiringGPUs == nil {
		d.retiringGPUs = make(map[string]PersistedTask)
	}
	d.retiringGPUs[pt.WorkUnitID] = pt
}

// A saved container may have started between the last snapshot and a
// crash, before the daemon recorded its ID. Find it by ownership labels.
// Never wake a worker to find out whether it can run on this machine.
func (d *Daemon) retireSavedGPU(ctx context.Context, pt PersistedTask, savedAt time.Time, conn *ServerConnection) {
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
	if stopped && (pt.ContainerID != "" || persistedRuntime(pt.RuntimeName) == runtime.RuntimeContainer) {
		cr, _ := d.runtimeRegistry.GetRuntime(runtime.RuntimeContainer).(*runtime.ContainerRuntime)
		stopped = cr != nil && cr.DiscardResumedUnit(ctx, pt.WorkUnitID)
	}
	if !stopped {
		d.keepGPUWorker(pt)
		return
	}
	d.gpuReservations.ReleaseAfterRecovery(pt.WorkUnitID)
	if !pt.RetireGPU.Dropped {
		d.abandonUnit(&runtime.WorkUnit{ID: pt.WorkUnitID}, conn, missingGPURequirements)
	}
	d.gpuRecoveryMu.Lock()
	delete(d.retiringGPUs, pt.WorkUnitID)
	d.gpuRecoveryMu.Unlock()
}

func (d *Daemon) pendingGPURetirements() []PersistedTask {
	d.gpuRecoveryMu.Lock()
	defer d.gpuRecoveryMu.Unlock()
	var pending []PersistedTask
	for _, pt := range d.retiringGPUs {
		pending = append(pending, pt)
	}
	return pending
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
		d.retireSavedGPU(ctx, pt, time.Time{}, conn)
	}
	if len(pending) != len(d.pendingGPURetirements()) {
		d.persistActiveTasks()
	}
	if cr, ok := d.runtimeRegistry.GetRuntime(runtime.RuntimeContainer).(*runtime.ContainerRuntime); ok && cr != nil {
		cr.ReconcileGPUCleanup(ctx, handled)
	}
}
