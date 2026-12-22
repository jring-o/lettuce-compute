package runtime

import (
	"context"
	"errors"
	"path/filepath"
	"strconv"
	"time"
)

// WorkUnitIDLabel is the container label the volunteer stamps on every work-unit
// container at creation. It identifies a container as a Lettuce work-unit
// container, so the stranded-container reaper can find and remove leftovers
// without ever touching an unrelated container.
const WorkUnitIDLabel = "lettuce.work-unit-id"

// DataDirLabel is the container label naming the data directory of the
// volunteer that created the container. Two volunteers can share one engine
// (two data dirs on one machine), and a head can hand a unit from one to the
// other, so the unit id alone does not say whose container it is; the label
// keeps each volunteer from ever removing the other's. A container without it
// was created by a build before the label existed and is treated as this
// volunteer's own — those are exactly the leftovers a first launch after the
// upgrade must clean up (TB-74).
const DataDirLabel = "lettuce.data-dir"

// ContainerEngineID stays local. Even the same socket can be served by
// Docker on one launch and Podman on the next.
type ContainerEngineID struct {
	Backend ContainerBackend `json:"backend"`
	Socket  string           `json:"socket"`
	Engine  string           `json:"engine"`
}

func (c *ContainerRuntime) EngineID() ContainerEngineID {
	return ContainerEngineID{Backend: c.backend, Socket: c.engineSocket, Engine: c.engine}
}

// ownsContainer reports whether a labelled work-unit container is this
// volunteer's to manage: it names this data dir, or predates the label.
func (c *ContainerRuntime) ownsContainer(ct ContainerSummary) bool {
	dir, labelled := ct.Labels[DataDirLabel]
	return !labelled || dir == c.dataDir
}

// ReapStrandedContainers force-removes this volunteer's own leftover work-unit
// containers (labeled WorkUnitIDLabel) — those whose unit it no longer owns (an
// active slot or a resumed prefetch unit) — in ANY state. A crash, OOM kill, or
// dirty shutdown skips the normal post-run removal and leaves a container
// created, exited or dead; while it lingers it (a) pins the leaf image — the
// non-force image reaper cannot reclaim an image any container still
// references — and (b) accumulates without bound. A quit that suspended the
// unit leaves its container PAUSED, holding its full memory: when the next
// session could not adopt it (see ResumeWorkUnitContainer), it is a leftover
// like any other, and on a Podman-machine host one frozen 7 GB job is enough to
// kill the next one at model load (exit 137 — TB-74). Running counts too: a
// unit this volunteer does not own has no slot supervising its container.
// Removing them unpins the images and frees the memory.
//
// It is deliberately conservative in what it considers: only containers
// carrying the lettuce work-unit label (never an operator's own containers),
// only this volunteer's own (DataDirLabel), and never a container whose unit
// the volunteer still owns (a just-resumed task's freshly-created container,
// briefly "created", or the container a resumed slot adopted). Best-effort:
// every failure is logged and ignored; it must never block startup.
// ownedWorkUnitIDs may be nil.
func (c *ContainerRuntime) ReapStrandedContainers(ctx context.Context, ownedWorkUnitIDs map[string]bool) {
	containers, err := c.dockerClient.ContainerList(ctx, WorkUnitIDLabel)
	if err != nil {
		c.logger.Debug("ReapStrandedContainers: list failed, skipping", "error", err)
		return
	}

	var removed int
	for _, ct := range containers {
		if !c.ownsContainer(ct) {
			continue // another volunteer's, sharing this engine — leave it
		}
		if wu := ct.Labels[WorkUnitIDLabel]; wu != "" && ownedWorkUnitIDs[wu] {
			continue // a unit we just resumed or still own — leave it
		}
		if err := c.dockerClient.ContainerRemove(ctx, ct.ID); err != nil {
			c.logger.Debug("ReapStrandedContainers: skipped container",
				"container", shortImageID(ct.ID), "state", ct.State, "error", err)
			continue
		}
		removed++
		c.logger.Info("removed stranded work-unit container",
			"container", shortImageID(ct.ID), "state", ct.State,
			"work_unit_id", ct.Labels[WorkUnitIDLabel])
	}
	if removed > 0 {
		c.logger.Info("reaped stranded work-unit containers (unpins their images for the image reaper)",
			"removed", removed)
	}
}

// StrandedGPUWorker is a container of this volunteer that was given a GPU
// and that no saved task accounts for.
type StrandedGPUWorker struct {
	WorkUnitID  string
	LeafID      string
	ContainerID string
	DeviceID    string
	WorkDir     string // the directory its binds may still use; "" if unknown
}

// StrandedGPUContainers lists this volunteer's containers that carry a GPU
// device label, may still be running, and belong to no unit in known. Each
// keeps its card busy until the engine confirms it is gone, so the caller
// must reserve those cards before any new work can choose one. A container
// that has exited or died no longer holds a device.
func (c *ContainerRuntime) StrandedGPUContainers(ctx context.Context, known map[string]bool) ([]StrandedGPUWorker, error) {
	containers, err := c.dockerClient.ContainerList(ctx, WorkUnitIDLabel)
	if err != nil {
		return nil, err
	}
	var out []StrandedGPUWorker
	for _, ct := range containers {
		unit, device := ct.Labels[WorkUnitIDLabel], ct.Labels[gpuDeviceLabel]
		if unit == "" || device == "" || known[unit] || !c.ownsContainer(ct) || ct.State == "exited" || ct.State == "dead" {
			continue
		}
		w := StrandedGPUWorker{WorkUnitID: unit, LeafID: ct.Labels["lettuce.leaf-id"], ContainerID: ct.ID, DeviceID: device}
		if ValidateWorkUnitID(unit) == nil {
			w.WorkDir = filepath.Join(c.dataDir, "container-work", unit)
		}
		out = append(out, w)
	}
	return out, nil
}

// workUnitContainers returns this volunteer's own containers for one work
// unit, in any state — normally none or one; two is the TB-74 twin.
func (c *ContainerRuntime) workUnitContainers(ctx context.Context, workUnitID string) ([]ContainerSummary, error) {
	containers, err := c.dockerClient.ContainerList(ctx, WorkUnitIDLabel)
	if err != nil {
		return nil, err
	}
	var out []ContainerSummary
	for _, ct := range containers {
		if ct.Labels[WorkUnitIDLabel] == workUnitID && c.ownsContainer(ct) {
			out = append(out, ct)
		}
	}
	return out, nil
}

// OwnsSavedContainer identifies the original engine for an older snapshot
// that did not record a socket. Before a container ID was recorded,
// require both the unit and data directory labels.
func (c *ContainerRuntime) OwnsSavedContainer(ctx context.Context, unit, id string) bool {
	containers, err := c.workUnitContainers(ctx, unit)
	if err != nil {
		return false
	}
	for _, ct := range containers {
		if (id != "" && ct.ID == id) || (id == "" && ct.Labels[DataDirLabel] == c.dataDir) {
			return true
		}
	}
	return false
}

// SavedGPUWorker checks the whole unit. Only a single worker can be
// adopted by ID. Multiple workers require cleanup and a hold on all
// cards until their devices can be distinguished.
func (c *ContainerRuntime) SavedGPUWorker(ctx context.Context, unit string) (container, device string, present bool, err error) {
	containers, err := c.workUnitContainers(ctx, unit)
	if err != nil {
		return "", "", false, err
	}
	if len(containers) != 1 {
		return "", "", len(containers) != 0, nil
	}
	return containers[0].ID, containers[0].Labels[gpuDeviceLabel], true, nil
}

// RemoveWorkUnitContainers force-removes every container this volunteer holds
// for the work unit except keep (empty keeps none) and reports how many it
// removed. Execute calls it before creating a unit's container — a twin left by
// a previous session (one the relaunch could not adopt, or a stop the engine
// never confirmed) would otherwise run beside the new one on the same work dir,
// holding its memory — and when it adopts a persisted container, for that
// container's siblings (TB-74). The engine's remove is forced: a paused
// container cannot be removed otherwise. Best-effort; failures are logged.
func (c *ContainerRuntime) RemoveWorkUnitContainers(ctx context.Context, workUnitID, keep string) int {
	removed, _ := c.retireContainers(ctx, workUnitID, keep)
	return removed
}

// A count alone cannot distinguish "none exist" from "none could be
// removed". Only a successful all-state listing and a terminal state or
// successful removal for each owned container prove that the unit stopped.
func (c *ContainerRuntime) retireContainers(ctx context.Context, workUnitID, keep string) (int, bool) {
	containers, err := c.workUnitContainers(ctx, workUnitID)
	if err != nil {
		c.logger.Debug("RemoveWorkUnitContainers: list failed, skipping", "work_unit_id", workUnitID, "error", err)
		return 0, false
	}
	return c.retireListedContainers(ctx, workUnitID, keep, containers)
}

func (c *ContainerRuntime) retireListedContainers(ctx context.Context, workUnitID, keep string, containers []ContainerSummary) (int, bool) {
	removed := 0
	stopped := true
	for _, ct := range containers {
		if ct.ID == keep {
			continue
		}
		if err := c.dockerClient.ContainerRemove(ctx, ct.ID); err != nil {
			if ct.State != "exited" && ct.State != "dead" && !c.confirmStopped(ctx, ct.ID, err) {
				stopped = false
			}
			c.logger.Warn("failed to remove leftover container of this unit",
				"work_unit_id", workUnitID, "container", shortImageID(ct.ID), "state", ct.State, "error", err)
			continue
		}
		removed++
		c.logger.Info("removed leftover container of this unit",
			"work_unit_id", workUnitID, "container", shortImageID(ct.ID), "state", ct.State)
	}
	return removed, stopped
}

func (c *ContainerRuntime) confirmStopped(ctx context.Context, id string, removeErr error) bool {
	if IsContainerNotFound(removeErr) {
		return true
	}
	inspector, ok := c.dockerClient.(interface {
		ContainerStopped(context.Context, string) (bool, error)
	})
	if !ok {
		return false
	}
	stopped, err := inspector.ContainerStopped(ctx, id)
	return IsContainerNotFound(err) || (err == nil && stopped)
}

// ResumeWorkUnitContainer reports whether the container a previous session
// recorded for the work unit is running again and can be adopted (see
// PrepareResult.OrphanContainerID): a paused one — suspended at quit — is
// unpaused, a running one — left by a crash — is taken as it is. Any other
// state (gone, exited, created, dead) or a failed unpause reports false, and
// the caller re-executes the unit from its preserved work dir; Execute removes
// the leftover first. Only a paused or running container is adopted because
// only those are still the unit's own run: an exited one may be the tail of a
// stop this daemon issued, and collecting its output as a result would submit
// a partial run (TB-74).
func (c *ContainerRuntime) ResumeWorkUnitContainer(ctx context.Context, workUnitID, containerID string) bool {
	adopted, _ := c.resumeContainer(ctx, workUnitID, containerID, ExecutionSpec{})
	return adopted
}

// ResumeContainer checks the persisted GPU specification before unpausing.
// Re-execute older GPU containers without a device label rather than guessing.
func (c *ContainerRuntime) ResumeContainer(ctx context.Context, wu *WorkUnit, containerID string) bool {
	adopted, err := c.RestoreContainer(ctx, wu, containerID)
	if err != nil {
		c.logger.Warn("cannot retire old artifact mounts", "work_unit_id", wu.ID, "error", err)
	}
	return adopted
}

// RestoreContainer distinguishes a unit that can safely restart from one
// whose previous container could not be stopped. A bind mount can still
// refer to a replaced inode even after the cache path has been repaired.
// Recreate such containers from checkpoint before taking a new GPU grant.
func (c *ContainerRuntime) RestoreContainer(ctx context.Context, wu *WorkUnit, containerID string) (adopted bool, err error) {
	defer func() {
		if err != nil && wu.ExecutionSpec.GPURequired {
			c.deferGPUCleanup(wu.ID)
		}
	}()
	if wu.ExecutionSpec.GPURequired && (containerID == "" || len(wu.ExecutionSpec.SharedArtifacts) > 0) {
		// A worker can start after the slot snapshot. Without its exact
		// ID, retire any owned workers before requesting a new start.
		if _, stopped := c.retireContainers(ctx, wu.ID, ""); !stopped {
			return false, errors.New("cannot confirm previous GPU container stopped")
		}
		return false, nil
	}
	if len(wu.ExecutionSpec.SharedArtifacts) == 0 {
		return c.resumeContainer(ctx, wu.ID, containerID, wu.ExecutionSpec)
	}
	containers, err := c.workUnitContainers(ctx, wu.ID)
	if err != nil {
		return false, err
	}
	for _, ct := range containers {
		if ct.ID == containerID {
			return false, c.dockerClient.ContainerRemove(ctx, ct.ID)
		}
	}
	return false, nil
}

func (c *ContainerRuntime) resumeContainer(ctx context.Context, workUnitID, containerID string, spec ExecutionSpec) (bool, error) {
	containers, err := c.workUnitContainers(ctx, workUnitID)
	if err != nil {
		if spec.GPURequired {
			return false, err
		}
		c.logger.Warn("cannot look up the unit's persisted container; re-executing the unit",
			"work_unit_id", workUnitID, "container", shortImageID(containerID), "error", err)
		return false, nil
	}
	for _, ct := range containers {
		if ct.ID != containerID {
			continue
		}
		if ct.State == "running" || ct.State == "paused" {
			id := ct.Labels[gpuDeviceLabel]
			// Re-execution may fail to obtain any GPU before it can remove
			// leftovers. Retire this exact owned container before returning.
			if spec.GPURequired && id == "" {
				c.logger.Warn("cannot adopt GPU container without a device label", "work_unit_id", workUnitID)
				return false, c.dockerClient.ContainerRemove(ctx, ct.ID)
			}
			if id != "" {
				device, err := c.gpuPool.acquire(ctx, workUnitID, RuntimeContainer, spec, id)
				if err != nil {
					c.logger.Warn("cannot reclaim GPU for persisted container", "work_unit_id", workUnitID, "error", err)
					return false, c.dockerClient.ContainerRemove(ctx, ct.ID)
				}
				// A device ID alone cannot establish the original allowance.
				// An older container carries its previous environment even after
				// the volunteer lowers the limit. Recreate it if the grant is unknown.
				raw := ct.Labels[gpuGrantLabel]
				if grant, err := strconv.ParseInt(raw, 10, 64); err != nil || grant <= 0 || grant < int64(spec.MinGPUVRAMMB) || grant > device.card.allowedVRAMMB() {
					c.logger.Warn("cannot resume GPU container under the new memory allowance", "work_unit_id", workUnitID)
					if err := c.dockerClient.ContainerRemove(ctx, ct.ID); err != nil {
						return false, err
					}
					c.gpuPool.release(workUnitID)
					return false, nil
				}
			}
		}
		switch ct.State {
		case "running":
			c.logger.Info("persisted container is still running; adopting it",
				"work_unit_id", workUnitID, "container", shortImageID(containerID))
			return true, nil
		case "paused":
			if err := c.dockerClient.ContainerUnpause(ctx, containerID); err != nil {
				if ct.Labels[gpuDeviceLabel] != "" {
					if err := c.dockerClient.ContainerRemove(ctx, ct.ID); err != nil {
						return false, err
					}
					c.gpuPool.release(workUnitID)
				}
				c.logger.Warn("failed to unpause the unit's persisted container; re-executing the unit",
					"work_unit_id", workUnitID, "container", shortImageID(containerID), "error", err)
				return false, nil
			}
			c.logger.Info("unpaused the unit's persisted container; adopting it",
				"work_unit_id", workUnitID, "container", shortImageID(containerID))
			return true, nil
		default:
			if spec.GPURequired && ct.State != "exited" && ct.State != "dead" {
				return false, c.dockerClient.ContainerRemove(ctx, ct.ID)
			}
			c.logger.Info("persisted container is not resumable; re-executing the unit",
				"work_unit_id", workUnitID, "container", shortImageID(containerID), "state", ct.State)
			return false, nil
		}
	}
	c.logger.Info("persisted container no longer exists; re-executing the unit",
		"work_unit_id", workUnitID, "container", shortImageID(containerID))
	return false, nil
}

// DiscardResumedUnit undoes a successful resume if admission failed before
// supervision started. Never free the card before removing its container.
func (c *ContainerRuntime) DiscardResumedUnit(ctx context.Context, unit string) bool {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	p := c.gpuPool
	p.retireMu.Lock()
	defer p.retireMu.Unlock()
	return c.discard(ctx, unit)
}

func (c *ContainerRuntime) discard(ctx context.Context, unit string) bool {
	p := c.gpuPool
	p.mu.Lock()
	owner, pending := p.retiring[unit]
	p.mu.Unlock()
	if pending && owner != c.EngineID() {
		return false
	}
	containers, err := c.workUnitContainers(ctx, unit)
	stopped := false
	if err == nil {
		_, stopped = c.retireListedContainers(ctx, unit, "", containers)
	}
	if !stopped {
		if p.assigned(unit).card != nil {
			c.deferGPUCleanup(unit)
			// An unavailable list may have left only the previous
			// snapshot's device. Prefer a fresh, owned worker label.
			if len(containers) > 1 {
				p.updateRecoveryDevice(unit, "")
			} else if len(containers) == 1 && containers[0].Labels[gpuDeviceLabel] != "" {
				p.updateRecoveryDevice(unit, containers[0].Labels[gpuDeviceLabel])
			}
		}
		return false
	}
	p.mu.Lock()
	delete(p.retiring, unit)
	p.mu.Unlock()
	p.release(unit)
	return true
}

func (c *ContainerRuntime) deferGPUCleanup(unit string) {
	p := c.gpuPool
	p.HoldForRecovery(unit, "")
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.retiring == nil {
		p.retiring = make(map[string]ContainerEngineID)
	}
	p.retiring[unit] = c.EngineID()
}

// ReconcileGPUCleanup retries failed removals, including after the daemon
// reconnected to the engine. Never hold the device lock across engine calls.
func (c *ContainerRuntime) ReconcileGPUCleanup(ctx context.Context, handled map[string]bool) {
	p := c.gpuPool
	if !p.retireMu.TryLock() {
		return
	}
	defer p.retireMu.Unlock()
	p.mu.Lock()
	var units []string
	for unit, owner := range p.retiring {
		if owner == c.EngineID() && !handled[unit] {
			units = append(units, unit)
		}
	}
	p.mu.Unlock()
	for _, unit := range units {
		if ctx.Err() != nil {
			return
		}
		c.discard(ctx, unit)
	}
}
