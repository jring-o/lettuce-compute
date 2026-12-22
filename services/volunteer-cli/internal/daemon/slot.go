package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	lettucev1 "github.com/lettuce-compute/infrastructure/proto/lettuce/v1"
	"github.com/lettuce-compute/volunteer-cli/internal/runtime"
)

// Sentinel errors for per-task operations.
var (
	ErrTaskNotFound         = errors.New("task not found")
	ErrTaskAlreadySuspended = errors.New("task is already suspended")
	ErrTaskNotSuspended     = errors.New("task is not suspended")
	// ErrTaskStarting refuses a restart of a task that has not begun running
	// yet (its run-start is still in flight).
	ErrTaskStarting = errors.New("task is still starting; try again in a moment")
	ErrDaemonPaused = errors.New("cannot resume task while daemon is paused")

	// errStartWorkDropped is set as the slot's execErr when run-start (StartWork)
	// reports the unit is no longer ours (Ok=false) or fails terminally. It signals
	// "drop without submitting": the slot never executed, so there is nothing to
	// submit and nothing to abandon (the head already re-staged the unit via its
	// lapsed-reservation / deadline sweep). handleSlotResult treats a non-nil
	// result.Err as a no-submit outcome, which is exactly the drop behavior the
	// removed Heartbeat fast-path used to give the #20 reassigned-out case.
	errStartWorkDropped = errors.New("work unit dropped at run-start (no longer reserved for this volunteer)")

	// errGPUWorkerNotRecorded ends a GPU task whose process could not be
	// recorded on disk. The process was stopped before it could run
	// unrecorded, so nothing else can mistake its card for a free one.
	errGPUWorkerNotRecorded = errors.New("could not record the GPU task's process")
)

// startWorkTimeout bounds the run-start RPC so a slow/overloaded head can't stall
// a slot indefinitely before execution begins. On timeout the unit is dropped and
// reclaimed by the head's deadline/lapsed-reservation sweep.
const startWorkTimeout = 30 * time.Second

// ExecutionSlot represents a single execution slot that runs one WU at a time.
type ExecutionSlot struct {
	ID             int
	mu             sync.Mutex
	active         bool
	wu             *runtime.WorkUnit
	prep           *runtime.PrepareResult
	rt             runtime.Runtime
	conn           *ServerConnection
	cancel         context.CancelFunc
	startedAt      time.Time
	checkpoint     *CheckpointManager
	resumedFromCkp bool
	preserved      *PersistedTask // non-nil if work dir was preserved on shutdown
	processHandle  ProcessHandle  // for suspend/resume
	// workerStart is the start token of the native process behind
	// processHandle (processStartToken), saved with its PID.
	workerStart string
	suspended   bool
	// userSuspended marks a task the volunteer suspended on its own (the
	// per-task suspend verb). The automatic pauses leave it frozen when they
	// end: the CPU time limit resumes work every few seconds, and a task the
	// volunteer paused must not be resumed by it.
	userSuspended bool
	// executing is set once the unit's run has begun (after run-start), and
	// restart when the volunteer asked for the task to be run again from the
	// start with the current settings (RestartSlot).
	executing bool
	restart   bool
	// suspendPending records that a suspend (schedule gate / pause) was requested
	// while this slot was active but had no process handle yet — the window between
	// StartSlot marking a re-executed resume active and the runtime registering the
	// spawned process via PIDCallback. The deferred suspend is applied the moment the
	// handle is attached (see attachProcessHandle); without it a resumed task whose
	// handle appears after a one-shot SuspendAll would run unfrozen through the whole
	// off-schedule/pause window.
	suspendPending bool
	pausedAt       time.Time     // when current pause began (zero if not paused)
	totalPausedDur time.Duration // accumulated pause time during THIS daemon session
	fetchedAt      time.Time     // when the WU was fetched from server (from prefetch queue)

	// originalStartedAt is the first-ever start time of this work unit, carried across
	// resumes for reference. startedAt above is the start of the CURRENT session's
	// wall-clock segment (reset to now on every (re)start). elapsedBase/pausedBase hold
	// the run/paused time accumulated under previous sessions, so displayed elapsed and
	// CPU time advance only while the task actually runs and never count the time the
	// daemon was stopped between sessions.
	originalStartedAt time.Time
	elapsedBase       time.Duration
	pausedBase        time.Duration
}

// sessionElapsed returns the run time accumulated across all sessions: the bases
// carried from previous sessions plus this session's wall-clock segment. Caller holds slot.mu.
func (s *ExecutionSlot) sessionElapsed() time.Duration {
	return s.elapsedBase + time.Since(s.startedAt)
}

// sessionPaused returns the total paused time across all sessions, including any
// pause currently in progress. Caller holds slot.mu.
func (s *ExecutionSlot) sessionPaused() time.Duration {
	paused := s.pausedBase + s.totalPausedDur
	if !s.pausedAt.IsZero() {
		paused += time.Since(s.pausedAt)
	}
	return paused
}

// SlotResult is the outcome of a slot's execution.
type SlotResult struct {
	SlotID int
	WU     *runtime.WorkUnit
	Result *runtime.ExecutionResult
	Conn   *ServerConnection
	// Runtime is the runtime the slot executed the unit on. An execution error
	// that says the container engine stopped answering names it, so the
	// daemon takes THAT runtime out of service and not one a later probe has
	// since registered for the recovered engine (TB-80).
	Runtime        runtime.Runtime
	Err            error
	TotalPausedDur time.Duration // accumulated pause time for CPU time calculation
	VizBundlePath  string        // from PrepareResult; non-empty if leaf has viz bundle
	// FailureLogTail is a single-line excerpt of the unit's execution log,
	// captured only when the unit failed. It has to be read HERE, inside the
	// slot: the deferred cleanup below removes the work dir before this result
	// reaches the coordinator, so by the time the daemon decides to abandon the
	// unit the one artifact explaining the failure is already gone (TB-10).
	// Empty when the unit succeeded or the log could not be read.
	FailureLogTail string
	// Restart is set when the run ended because the volunteer asked for the
	// task to be restarted (RestartSlot): the work dir was kept, and the
	// daemon puts the unit back at the front of the buffer to run again
	// under the current settings. Prep, FetchedAt and CheckpointSequence are
	// what it needs for that.
	Restart            bool
	Prep               *runtime.PrepareResult
	FetchedAt          time.Time
	CheckpointSequence int32
}

// SlotManager owns a fixed pool of execution slots.
type SlotManager struct {
	slots        []*ExecutionSlot
	available    chan int        // IDs of available slots
	results      chan SlotResult // completed slot notifications
	logger       *slog.Logger
	shuttingDown atomic.Bool
}

// NewSlotManager creates a slot manager with the given number of slots.
func NewSlotManager(maxSlots int, logger *slog.Logger) *SlotManager {
	if maxSlots <= 0 {
		maxSlots = 1
	}
	slots := make([]*ExecutionSlot, maxSlots)
	available := make(chan int, maxSlots)
	for i := 0; i < maxSlots; i++ {
		slots[i] = &ExecutionSlot{ID: i}
		available <- i
	}
	return &SlotManager{
		slots:     slots,
		available: available,
		results:   make(chan SlotResult, maxSlots),
		logger:    logger,
	}
}

// StartSlot begins execution in the given slot with the provided pre-fetched item.
// The slot goroutine handles: checkpoint restore, run-start (StartWork), execution,
// cleanup.
//
// A slot that reserves a GPU is recorded on disk, with its card and the
// engine or runtime that will hold it, before anything can launch on that
// card. If that write fails the slot does not start and the card is free
// again: a worker the next launch has no record of could otherwise share
// its card with a new task.
func (sm *SlotManager) StartSlot(ctx context.Context, slotID int, item *PreFetchItem, d *Daemon) error {
	releaseGPU, err := runtime.ReserveGPU(ctx, item.Runtime, item.WU, item.Prep)
	if err != nil {
		return err
	}
	slot := sm.slots[slotID]
	slot.mu.Lock()
	slot.active = true
	slot.wu = item.WU
	slot.prep = item.Prep
	slot.rt = item.Runtime
	slot.conn = item.Conn
	// Start a fresh wall-clock segment for this session; carry forward the original
	// start time and the run/paused time accrued under previous sessions so elapsed/CPU
	// time excludes any daemon-down gap (see ExecutionSlot.sessionElapsed/sessionPaused).
	slot.startedAt = time.Now()
	if item.Prep != nil {
		slot.elapsedBase = item.Prep.ElapsedAccrued
		slot.pausedBase = item.Prep.PausedAccrued
		if !item.Prep.OriginalStartedAt.IsZero() {
			slot.originalStartedAt = item.Prep.OriginalStartedAt
		} else {
			slot.originalStartedAt = slot.startedAt
		}
	} else {
		slot.elapsedBase = 0
		slot.pausedBase = 0
		slot.originalStartedAt = slot.startedAt
	}
	slot.resumedFromCkp = false
	slot.preserved = nil
	slot.fetchedAt = item.FetchedAt
	slot.totalPausedDur = 0
	slot.pausedAt = time.Time{}
	// A resumed native worker is already running: every snapshot from now
	// on must carry its PID. Its slot reaches it only through the handle
	// opened when it was identified.
	slot.processHandle, slot.workerStart = nil, ""
	if item.Prep != nil && item.Prep.OrphanPID > 0 {
		slot.processHandle = NewNativeProcessHandle(item.Prep.OrphanPID)
		if item.Worker != nil {
			slot.workerStart = item.Worker.Task.PIDStart
			if item.Worker.Process != nil {
				slot.processHandle = item.Worker.Process
			}
		}
	}
	slot.mu.Unlock()

	if releaseGPU != nil && d != nil {
		if err := d.saveActiveTasks(); err != nil {
			slot.mu.Lock()
			slot.active, slot.wu, slot.prep, slot.rt, slot.conn = false, nil, nil, nil, nil
			slot.processHandle, slot.workerStart = nil, ""
			slot.mu.Unlock()
			releaseGPU()
			return fmt.Errorf("cannot record GPU task before launch: %w", err)
		}
	} else if d != nil {
		d.persistActiveTasks()
	}

	go sm.runSlot(ctx, slot, item, d, releaseGPU)
	return nil
}

// runSlot is the slot goroutine lifecycle.
func (sm *SlotManager) runSlot(ctx context.Context, slot *ExecutionSlot, item *PreFetchItem, d *Daemon, releaseGPU func()) {
	wu := item.WU
	prep := item.Prep
	rt := item.Runtime
	conn := item.Conn

	var execResult *runtime.ExecutionResult
	var execErr error
	// orphanGone is set once a resumed native worker's exit is confirmed.
	// Until then it keeps its card, whatever ended its supervision.
	orphanGone := prep == nil || prep.OrphanPID <= 0

	defer func() {
		// Read the execution log BEFORE either branch below: the cleanup branch
		// deletes the work dir, and the preserve branch keeps it but this result
		// still travels without it. Only on a failure — a unit that exited 0 has
		// nothing to explain (TB-10).
		var failureLogTail string
		if execErr != nil || (execResult != nil && execResult.ExitCode != 0) {
			failureLogTail = runtime.ExecutionLogSummary(prep.WorkDir, abandonReasonLogTailBytes)
		}

		// If daemon is shutting down and execution was interrupted (not completed
		// successfully), preserve the work directory for resumption on next startup.
		// A unit dropped at run-start (errStartWorkDropped) is no longer ours, so it
		// is never preserved — resuming it would only fail StartWork again.
		// A run ended by the volunteer's restart keeps its work dir, and with it
		// any checkpoint the leaf wrote, for the run that replaces it.
		slot.mu.Lock()
		restart := slot.restart && execErr != nil && !errors.Is(execErr, errStartWorkDropped)
		var restartCkptSeq int32
		if restart && slot.checkpoint != nil {
			restartCkptSeq = slot.checkpoint.Sequence()
		} else if restart {
			restartCkptSeq = wu.CheckpointSequence
		}
		fetchedAt := slot.fetchedAt
		slot.mu.Unlock()
		// Read once: a shutdown that begins while this runs must not leave a
		// restarted unit's work dir neither preserved nor handed back.
		shutting := sm.shuttingDown.Load()

		// Both a refused adoption and failed cleanup after Execute can
		// leave a live GPU worker, and so can a resumed native worker that
		// did not exit when stopped. Keep its ownership across shutdown.
		var pending bool
		if _, ok := rt.(*runtime.NativeRuntime); ok && wu.ExecutionSpec.GPURequired && d != nil && !orphanGone {
			pending = true
			restart = false
			slot.mu.Lock()
			pt := slot.persistedTask()
			slot.mu.Unlock()
			pt.RetireGPU = &gpuRetirement{SavedAt: time.Now(), Dropped: !errors.Is(execErr, context.Canceled)}
			d.keepGPUWorker(pt)
		}
		if cr, ok := rt.(*runtime.ContainerRuntime); ok && wu.ExecutionSpec.GPURequired && d != nil {
			if id, held := d.gpuReservations.PendingGPUCleanup(wu.ID); held {
				pending = true
				restart = false
				owner := cr.EngineID()
				d.keepGPUWorker(PersistedTask{
					WorkUnitID: wu.ID, LeafID: wu.LeafID, RuntimeName: runtime.RuntimeContainer,
					ServerGRPCAddress: conn.Config.GRPCAddress, VolunteerID: conn.VolunteerID,
					ExecutionSpec: wu.ExecutionSpec, WorkDir: prep.WorkDir, ContainerID: prep.OrphanContainerID,
					GPUDeviceID: id, GPUEngine: &owner,
					RetireGPU: &gpuRetirement{SavedAt: time.Now(), Dropped: !errors.Is(execErr, context.Canceled)},
				})
			}
		}
		if pending {
			sm.logger.Warn("keeping work directory until GPU worker stops", "work_unit_id", wu.ID)
		} else if shutting && execErr != nil && !errors.Is(execErr, errStartWorkDropped) {
			slot.mu.Lock()
			pt := slot.persistedTask()
			// The runtime finished cleanup. A failed removal took the pending
			// branch above, and a stopped native process has no PID to wake.
			pt.PID, pt.PIDStart, pt.GPUDeviceID, pt.GPUGrantMB = 0, "", "", 0
			pt.GPUContainerStopped = pt.GPUEngine != nil
			if !pt.GPUContainerStopped {
				pt.ContainerID = ""
			}
			slot.preserved = &pt
			slot.mu.Unlock()

			sm.logger.Info("preserving work directory for resume",
				"work_unit_id", wu.ID, "slot", slot.ID, "work_dir", prep.WorkDir)
		} else if restart {
			sm.logger.Info("task stopped for a restart; its work directory is kept for the new run",
				"work_unit_id", wu.ID, "slot", slot.ID)
		} else {
			// Normal completion or error without shutdown — clean up.
			if cleanErr := rt.Cleanup(prep); cleanErr != nil {
				sm.logger.Warn("cleanup failed", "work_unit_id", wu.ID, "slot", slot.ID, "error", cleanErr)
			}
		}

		// Capture pause duration and mark slot inactive in one lock acquisition.
		slot.mu.Lock()
		pausedDur := slot.totalPausedDur
		if !slot.pausedAt.IsZero() {
			pausedDur += time.Since(slot.pausedAt)
		}
		slot.active = false
		slot.wu = nil
		slot.prep = nil
		slot.rt = nil
		slot.conn = nil
		slot.cancel = nil
		slot.checkpoint = nil
		slot.resumedFromCkp = false
		slot.processHandle = nil
		slot.workerStart = ""
		slot.suspended = false
		slot.userSuspended = false
		slot.executing = false
		slot.restart = false
		slot.suspendPending = false
		slot.pausedAt = time.Time{}
		slot.totalPausedDur = 0
		slot.fetchedAt = time.Time{}
		slot.originalStartedAt = time.Time{}
		slot.elapsedBase = 0
		slot.pausedBase = 0
		slot.mu.Unlock()
		if item.Worker != nil && item.Worker.Process != nil {
			item.Worker.Process.Close()
		}

		// Send result.
		res := SlotResult{
			SlotID:         slot.ID,
			WU:             wu,
			Result:         execResult,
			Conn:           conn,
			Runtime:        rt,
			Err:            execErr,
			TotalPausedDur: pausedDur,
			VizBundlePath:  prep.VizBundlePath,
			FailureLogTail: failureLogTail,
		}
		if restart && !shutting {
			res.Restart = true
			res.Prep = prep
			res.FetchedAt = fetchedAt
			res.CheckpointSequence = restartCkptSeq
		}
		sm.results <- res

		// Return slot to available pool.
		sm.available <- slot.ID
	}()

	if releaseGPU != nil {
		defer releaseGPU()
	}

	// Restore checkpoint if applicable. The task counts as resumed only when a
	// checkpoint was actually restored.
	if wu.HasCheckpoint && wu.CheckpointIntervalSeconds > 0 {
		restored := d.restoreCheckpoint(ctx, wu, prep, conn)
		slot.mu.Lock()
		slot.resumedFromCkp = restored
		slot.mu.Unlock()
	}

	// Create cancellable execution context.
	execCtx, cancelExec := context.WithCancel(ctx)
	defer cancelExec()
	slot.mu.Lock()
	slot.cancel = cancelExec
	slot.mu.Unlock()

	// Start checkpoint manager if enabled.
	var checkpointMgr *CheckpointManager
	if wu.CheckpointIntervalSeconds > 0 {
		checkpointMgr = &CheckpointManager{
			client:   conn.Client,
			logger:   sm.logger,
			workDir:  prep.WorkDir,
			wu:       wu,
			volID:    conn.VolunteerID,
			pubKey:   d.pubKey,
			interval: time.Duration(wu.CheckpointIntervalSeconds) * time.Second,
			sequence: wu.CheckpointSequence,
			stopCh:   make(chan struct{}),
			doneCh:   make(chan struct{}),
		}
		slot.mu.Lock()
		slot.checkpoint = checkpointMgr
		slot.mu.Unlock()
		go func() {
			defer close(checkpointMgr.doneCh)
			checkpointMgr.Run(execCtx)
		}()
	}

	// A resumed native process reserved its physical device before being
	// unfrozen. It is not this process's child, so its exit is not reported:
	// release the card only once that exit has been seen, however the slot
	// ends. An unconfirmed worker becomes a pending cleanup (above).
	if prep != nil && prep.OrphanPID > 0 && wu.ExecutionSpec.GPURequired {
		if nr, ok := rt.(*runtime.NativeRuntime); ok {
			defer func() {
				if orphanGone {
					nr.ReleaseGPU(wu.ID)
				}
			}()
		}
	}

	// Run-start: the slot is now actually executing a unit pulled from the work
	// buffer. With per-task heartbeats removed, the head's QUEUED -> ASSIGNED
	// transition (and the deadline clock start) is performed by an explicit
	// StartWork RPC here, replacing the old first-RUNNING-heartbeat run-start.
	// Liveness from here is deadline-based.
	//
	// A saved task can lose files after a change of client. Digest the
	// declarations this slot actually has, including on resume when the
	// original assignment message is gone. If the head refuses the files
	// or the reservation has lapsed, drop the task before execution.
	if d != nil && conn != nil && conn.Client != nil {
		var files []*lettucev1.SharedArtifact
		for _, file := range wu.ExecutionSpec.SharedArtifacts {
			files = append(files, &lettucev1.SharedArtifact{
				Name: file.Name, Url: file.URL, Sha256: file.SHA256, SizeBytes: file.SizeBytes,
			})
		}
		swCtx, swCancel := context.WithTimeout(execCtx, startWorkTimeout)
		swResp, swErr := conn.Client.StartWork(swCtx, &lettucev1.StartWorkRequest{
			WorkUnitId:            wu.ID,
			VolunteerId:           conn.VolunteerID,
			SharedArtifactsSha256: lettucev1.SharedArtifactsDigest(files),
		})
		swCancel()
		if swErr != nil {
			// A terminal rejection (NotFound/FailedPrecondition/PermissionDenied/
			// InvalidArgument) means the unit is definitively not run-startable for us;
			// drop it. Anything else (transport blip, ResourceExhausted shed,
			// DeadlineExceeded) also drops THIS attempt — the unit stays QUEUED/reserved
			// at the head and is reclaimed by its reservation window, so we never run a
			// unit the head doesn't believe is ours.
			sm.logger.Warn("run-start StartWork failed; dropping unit",
				"work_unit_id", wu.ID, "slot", slot.ID, "error", swErr)
			cancelExec()
			orphanGone = sm.killDroppedOrphan(slot, wu, prep, rt, item.Worker)
			execErr = errStartWorkDropped
			return
		}
		if !swResp.GetOk() {
			sm.logger.Info("run-start denied (unit reassigned or reservation lapsed); dropping unit",
				"work_unit_id", wu.ID, "slot", slot.ID, "message", swResp.GetMessage())
			cancelExec()
			orphanGone = sm.killDroppedOrphan(slot, wu, prep, rt, item.Worker)
			execErr = errStartWorkDropped
			return
		}
		sm.logger.Info("run-start StartWork ok", "work_unit_id", wu.ID, "slot", slot.ID, "server", conn.Name, "leaf_id", wu.LeafID)
	}
	slot.mu.Lock()
	slot.executing = true
	slot.mu.Unlock()

	// Wire process handle callbacks for suspend/resume. A native GPU
	// worker's PID is on disk before Execute lets it run on: a crash after
	// this point leaves a record the next launch can verify and wait for.
	if prep != nil {
		// The slot holds the new process's PID from the moment it exists, so
		// a suspend, including suspend-and-quit, reaches it and every
		// snapshot names it. Suspend-and-quit waits for a start in progress
		// and holds back any later one: its slot stays active, so the task
		// is saved with its work directory and starts at the next launch.
		attach := func(pid int) {
			start, _ := processStartFunc(pid)
			slot.mu.Lock()
			slot.workerStart = start
			slot.mu.Unlock()
			sm.attachProcessHandle(slot, NewNativeProcessHandle(pid))
		}
		prep.StartGuard = func(start func() (int, error)) (int, error) {
			if d != nil {
				d.launchMu.RLock()
				if d.quitting {
					d.launchMu.RUnlock()
					<-execCtx.Done()
					return 0, execCtx.Err()
				}
				defer d.launchMu.RUnlock()
			}
			pid, err := start()
			if err == nil {
				attach(pid)
			}
			return pid, err
		}
		prep.PIDCallback = func(pid int) error {
			slot.mu.Lock()
			attached := slot.processHandle != nil && slot.processHandle.PID() == pid
			start := slot.workerStart
			slot.mu.Unlock()
			if !attached {
				attach(pid)
				slot.mu.Lock()
				start = slot.workerStart
				slot.mu.Unlock()
			}
			if d != nil && wu.ExecutionSpec.GPURequired {
				// Without its start time a later launch could not tell this
				// worker from another process that takes its PID.
				if start == "" {
					return fmt.Errorf("%w: its start time could not be read", errGPUWorkerNotRecorded)
				}
				if err := d.saveActiveTasks(); err != nil {
					return fmt.Errorf("%w: %v", errGPUWorkerNotRecorded, err)
				}
			}
			return nil
		}
		if cr, ok := rt.(*runtime.ContainerRuntime); ok {
			prep.ContainerIDCallback = func(containerID string) {
				sm.attachProcessHandle(slot, NewContainerProcessHandle(cr.Client(), containerID))
			}
		}
	}

	// Execute or adopt orphan — blocks until completion or context cancellation.
	if prep.OrphanPID > 0 {
		// Orphan resume: process is already running (we resumed it from frozen).
		// Poll until it exits instead of starting a new one.
		alive := func() bool { return isProcessAliveFunc(prep.OrphanPID) }
		if item.Worker != nil && item.Worker.Process != nil {
			alive = item.Worker.Process.Alive
		}
		execResult, execErr = waitForOrphan(execCtx, wu, prep, alive)
		// Any outcome but a cancellation or the deadline saw the process exit.
		// Otherwise it is still running: restart, abort, shutdown and the
		// deadline all stop it, and its card waits for the confirmed exit.
		orphanGone = !errors.Is(execErr, context.Canceled) && !errors.Is(execErr, context.DeadlineExceeded)
		if !orphanGone {
			orphanGone = sm.stopResumedWorker(slot, wu, prep, item.Worker)
		}
	} else {
		execResult, execErr = rt.Execute(execCtx, wu, prep)
		// The process has been waited for, so its PID may already belong to
		// another process: no later suspend may use it.
		slot.mu.Lock()
		if _, native := slot.processHandle.(*nativeProcessHandle); native {
			slot.processHandle = nil
		}
		slot.mu.Unlock()
	}

	// Stop checkpoint manager once execution completes so a final checkpoint is saved.
	if checkpointMgr != nil {
		checkpointMgr.Stop()
	}
}

// isProcessAliveFunc is the function used to check whether a PID is still running.
// It defaults to the platform-specific isProcessAlive. Tests override this to
// avoid calling real system APIs.
var isProcessAliveFunc = isProcessAlive

// savedWorkerStopGrace is how long a resumed native worker being stopped has
// to write a final checkpoint before it is killed.
const savedWorkerStopGrace = 10 * time.Second

// killDroppedOrphan stops a resumed orphan whose reservation lapsed at
// run-start and reports whether nothing of it can still be running. A normal
// (non-orphan) drop has no process yet and is a no-op here; only a resumed
// orphan (OrphanPID > 0) was already unfrozen and would otherwise burn CPU
// unmonitored after runSlot deletes its work dir. An adopted container
// (OrphanContainerID, TB-74) was likewise already unpaused; it is removed, since
// nothing else would ever supervise it. A removal the engine does not confirm
// leaves the card with a pending cleanup (DiscardResumedUnit).
func (sm *SlotManager) killDroppedOrphan(slot *ExecutionSlot, wu *runtime.WorkUnit, prep *runtime.PrepareResult, rt runtime.Runtime, worker *savedWorker) bool {
	if prep == nil {
		return true
	}
	if prep.OrphanContainerID != "" {
		if cr, ok := rt.(*runtime.ContainerRuntime); ok && cr != nil {
			sm.logger.Info("removing adopted container whose reservation lapsed at run-start",
				"work_unit_id", wu.ID, "slot", slot.ID, "container", prep.OrphanContainerID)
			cr.DiscardResumedUnit(context.Background(), wu.ID)
		}
		return true
	}
	if prep.OrphanPID <= 0 {
		return true
	}
	sm.logger.Info("terminating resumed orphan whose reservation lapsed at run-start",
		"work_unit_id", wu.ID, "slot", slot.ID, "pid", prep.OrphanPID)
	return sm.stopResumedWorker(slot, wu, prep, worker)
}

// stopResumedWorker stops a resumed native worker after verifying it is the
// process the saved record names, and reports whether its exit was seen. A
// worker that cannot be verified is not signalled.
func (sm *SlotManager) stopResumedWorker(slot *ExecutionSlot, wu *runtime.WorkUnit, prep *runtime.PrepareResult, worker *savedWorker) bool {
	if worker == nil {
		sm.logger.Warn("cannot verify resumed worker; leaving it unsignalled",
			"work_unit_id", wu.ID, "slot", slot.ID, "pid", prep.OrphanPID)
		return false
	}
	pt := worker.Task
	pt.PID = prep.OrphanPID
	ctx, cancel := context.WithTimeout(context.Background(), savedWorkerStopGrace+savedWorkerExitWait+time.Second)
	defer cancel()
	var err error
	if worker.Process != nil {
		err = worker.Process.stop(ctx, savedWorkerStopGrace)
	} else {
		err = stopSavedWorker(ctx, pt, worker.SavedAt, savedWorkerStopGrace)
	}
	if err != nil {
		sm.logger.Warn("resumed worker not confirmed stopped",
			"work_unit_id", wu.ID, "slot", slot.ID, "pid", pt.PID, "error", err)
		return false
	}
	return true
}

// waitForOrphan polls a previously-frozen orphan process until it exits or the
// context is cancelled. Used when resuming processes from a previous "tray quit"
// session — the process is already running, we just need to wait for it to finish.
//
// alive reports whether the process is still running. It must ask the
// process itself, not whichever process holds its PID now (savedProcess).
func waitForOrphan(ctx context.Context, wu *runtime.WorkUnit, prep *runtime.PrepareResult, alive func() bool) (*runtime.ExecutionResult, error) {
	// Bound the resume by the unit's deadline the same way Execute bounds a fresh run
	// (native.go): a full deadline window per resume session, so a hung resumed process
	// can't occupy the slot until the next daemon restart. The head's per-copy clock
	// stays authoritative — this is a local resource bound, not the protocol clock.
	// 0 means unbounded.
	if wu.DeadlineSeconds > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(wu.DeadlineSeconds)*time.Second)
		defer cancel()
	}

	start := time.Now()
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			// Split on the cancellation cause: a deadline means the unit is out of
			// time and fails. Either way the process is still running and is not
			// this daemon's child; the slot stops it after verifying its identity
			// (stopResumedWorker) and keeps its GPU until the exit is seen.
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return nil, fmt.Errorf("orphan resume: deadline (%ds) exceeded: %w", wu.DeadlineSeconds, context.DeadlineExceeded)
			}
			return nil, ctx.Err()
		case <-ticker.C:
			if !alive() {
				// Process completed. Read output from work directory.
				wallClock := int64(time.Since(start).Seconds())
				outputPath := filepath.Join(prep.WorkDir, "output.dat")
				// BG-15c: an orphan-resumed unit's output.dat is leaf-controlled; read
				// it through the shared symlink-safe, size-capped reader so a planted
				// symlink cannot exfiltrate its target (and a giant file cannot balloon
				// daemon RAM). A refusal (symlink/size) or a missing file is now a
				// failure, not a fabricated empty success: a crashed or killed orphan
				// must not submit stale-or-nil output as a valid result. A present-but-
				// empty file still succeeds — the head adjudicates content.
				output, err := runtime.ReadRegularNoFollow(outputPath)
				if err != nil {
					return nil, fmt.Errorf("orphan resume: output.dat missing or unreadable after process exit: %w", err)
				}

				return &runtime.ExecutionResult{
					ExitCode:   0,
					OutputData: output,
					Metrics: runtime.ExecutionMetrics{
						WallClockSeconds: wallClock,
					},
				}, nil
			}
		}
	}
}

// WaitForCompletion blocks until a slot completes and returns its result.
func (sm *SlotManager) WaitForCompletion(ctx context.Context) (SlotResult, error) {
	select {
	case <-ctx.Done():
		return SlotResult{}, ctx.Err()
	case result := <-sm.results:
		return result, nil
	}
}

// TryGetResult returns a completed slot result if one is available, or false.
func (sm *SlotManager) TryGetResult() (SlotResult, bool) {
	select {
	case result := <-sm.results:
		return result, true
	default:
		return SlotResult{}, false
	}
}

// ActiveCount returns the number of currently active slots.
func (sm *SlotManager) ActiveCount() int {
	count := 0
	for _, slot := range sm.slots {
		slot.mu.Lock()
		if slot.active {
			count++
		}
		slot.mu.Unlock()
	}
	return count
}

// ActiveCountForLeaf returns the number of active slots running a unit of the
// leaf.
func (sm *SlotManager) ActiveCountForLeaf(leafID string) int {
	count := 0
	for _, slot := range sm.slots {
		slot.mu.Lock()
		if slot.active && slot.wu != nil && slot.wu.LeafID == leafID {
			count++
		}
		slot.mu.Unlock()
	}
	return count
}

// ActiveWorkUnits returns the work units of all currently active slots. Used by
// the client work buffer to account for in-flight (running) work toward the
// hours-based buffer target.
func (sm *SlotManager) ActiveWorkUnits() []*runtime.WorkUnit {
	var wus []*runtime.WorkUnit
	for _, slot := range sm.slots {
		slot.mu.Lock()
		if slot.active && slot.wu != nil {
			wus = append(wus, slot.wu)
		}
		slot.mu.Unlock()
	}
	return wus
}

// ActiveElapsedByUnit returns, per active slot's work unit, the COMPUTE time it
// has accrued across sessions: sessionElapsed minus sessionPaused, so suspended
// stretches do not read as progress (the TB-18 lesson) and daemon-down gaps never
// count. The work buffer's refill trigger subtracts it from each running unit's
// estimate so booked-but-mostly-done work does not overstate the remaining
// runway (TB-34).
func (sm *SlotManager) ActiveElapsedByUnit() map[string]time.Duration {
	out := make(map[string]time.Duration)
	for _, slot := range sm.slots {
		slot.mu.Lock()
		if slot.active && slot.wu != nil {
			ran := slot.sessionElapsed() - slot.sessionPaused()
			if ran < 0 {
				ran = 0
			}
			out[slot.wu.ID] = ran
		}
		slot.mu.Unlock()
	}
	return out
}

// ActiveWorkDirs returns the per-unit work directories of all currently active slots.
// Used by the startup orphaned-work-dir GC (#58) to know which dirs are owned by a
// running slot (and so must NOT be reaped). A slot with no prep (not yet started) or an
// empty WorkDir contributes nothing.
func (sm *SlotManager) ActiveWorkDirs() []string {
	var dirs []string
	for _, slot := range sm.slots {
		slot.mu.Lock()
		if slot.active && slot.prep != nil && slot.prep.WorkDir != "" {
			dirs = append(dirs, slot.prep.WorkDir)
		}
		slot.mu.Unlock()
	}
	return dirs
}

// GetCurrentTasks returns info about all active slots' work units. estimate,
// when non-nil, supplies each unit's expected total seconds from its leaf and
// FP-ops estimate (the daemon's estSecondsForUnit); 0 leaves it unknown.
func (sm *SlotManager) GetCurrentTasks(estimate func(leafID string, rscFpopsEst float64) float64) []CurrentTask {
	var tasks []CurrentTask
	for _, slot := range sm.slots {
		slot.mu.Lock()
		if slot.active && slot.wu != nil {
			// Run/paused time accrued across all sessions (excludes any daemon-down gap).
			elapsedDur := slot.sessionElapsed()
			pausedDur := slot.sessionPaused()

			task := CurrentTask{
				WorkUnitID:            slot.wu.ID,
				LeafID:                slot.wu.LeafID,
				StartedAt:             slot.originalStartedAt,
				ElapsedSeconds:        int(elapsedDur.Seconds()),
				ResumedFromCheckpoint: slot.resumedFromCkp,
				Suspended:             slot.suspended,
				UserSuspended:         slot.userSuspended,
				TotalPausedSeconds:    int(pausedDur.Seconds()),
				DeadlineSeconds:       slot.wu.DeadlineSeconds,
				RuntimeType:           slot.wu.Runtime,
				FetchedAt:             slot.fetchedAt,
				CPUCores:              slot.wu.CPUGrant.Cores,
			}
			if slot.wu.ExecutionSpec.Image != "" {
				task.ContainerImage = slot.wu.ExecutionSpec.Image
			}
			if slot.conn != nil {
				task.ServerName = slot.conn.Config.DisplayName()
			}
			if slot.processHandle != nil {
				task.ProcessID = slot.processHandle.PID()
			}
			if slot.prep != nil {
				task.WorkDir = slot.prep.WorkDir
				task.VizBundlePath = slot.prep.VizBundlePath
			}
			if slot.checkpoint != nil {
				task.CheckpointSequence = slot.checkpoint.Sequence()
				task.LastCheckpointAt = slot.checkpoint.LastSaveAt()
			}
			if estimate != nil {
				task.EstimatedSeconds = estimate(slot.wu.LeafID, slot.wu.RscFpopsEst)
			}
			tasks = append(tasks, task)
		}
		slot.mu.Unlock()
	}
	return tasks
}

// StopAll waits for all active slots to complete their current WU.
// Does not cancel them — graceful wait. Results remain in the results channel
// for the caller to drain via TryGetResult.
func (sm *SlotManager) StopAll() {
	for sm.ActiveCount() > 0 {
		time.Sleep(50 * time.Millisecond)
	}
}

// TotalActiveMemoryMB returns the sum of the memory booked by all active
// slots' WUs, each booked at book(wu). BG-16: the daemon books a unit at
// BookedMemMB against its runtime's budget (bookedMemMB) — the same clamped
// number that runtime enforces — so admission and enforcement share one
// denominator; a book that returns 0 for some units sums the others alone
// (the container units, for the container budget — TB-85).
func (sm *SlotManager) TotalActiveMemoryMB(book func(*runtime.WorkUnit) int) int {
	total := 0
	for _, slot := range sm.slots {
		slot.mu.Lock()
		if slot.active && slot.wu != nil {
			total += book(slot.wu)
		}
		slot.mu.Unlock()
	}
	return total
}

// TotalActiveCPUCores returns the sum of the CPU cores booked by all active
// slots' WUs, each booked at book(wu) — the daemon's bookedCPUCores, the
// task's grant — so admission keeps the sum of the grants within
// max_cpu_cores.
func (sm *SlotManager) TotalActiveCPUCores(book func(*runtime.WorkUnit) int) int {
	total := 0
	for _, slot := range sm.slots {
		slot.mu.Lock()
		if slot.active && slot.wu != nil {
			total += book(slot.wu)
		}
		slot.mu.Unlock()
	}
	return total
}

// OwnProcesses lists the containers of the active container tasks, with the
// engine client that can read their stats, and counts the active native
// tasks — what the yield monitor subtracts from the machine's load as
// Lettuce's own (TB-83). WASM tasks run inside the daemon process and need
// no entry.
func (sm *SlotManager) OwnProcesses() (containers []OwnContainer, nativeTasks int) {
	for _, slot := range sm.slots {
		slot.mu.Lock()
		if slot.active && slot.processHandle != nil {
			switch h := slot.processHandle.(type) {
			case *containerProcessHandle:
				containers = append(containers, OwnContainer{Client: h.client, ContainerID: h.containerID})
			case *nativeProcessHandle:
				nativeTasks++
			}
		}
		slot.mu.Unlock()
	}
	return containers, nativeTasks
}

// ActiveGPUCount returns the number of active slots running GPU work units.
// Used by admission to keep at most one GPU work unit per physical GPU so
// concurrent units never oversubscribe VRAM.
func (sm *SlotManager) ActiveGPUCount() int {
	count := 0
	for _, slot := range sm.slots {
		slot.mu.Lock()
		if slot.active && slot.wu != nil && slot.wu.ExecutionSpec.GPURequired {
			count++
		}
		slot.mu.Unlock()
	}
	return count
}

// AvailableSlotID returns an available slot ID without blocking, or -1 if none available.
func (sm *SlotManager) AvailableSlotID() int {
	select {
	case id := <-sm.available:
		return id
	default:
		return -1
	}
}

// ReturnSlotID returns a slot ID to the available pool (used when we decide not to use it).
func (sm *SlotManager) ReturnSlotID(id int) {
	sm.available <- id
}

// SetShuttingDown signals that the daemon is shutting down. Active slots will
// preserve their work directories instead of cleaning up.
func (sm *SlotManager) SetShuttingDown() {
	sm.shuttingDown.Store(true)
}

// SuspendAll freezes all active slot processes via OS-level suspension. The
// slots are suspended in parallel: a container is paused through its engine,
// which takes a noticeable fraction of a second, and the CPU time limit
// pauses everything every few seconds.
func (sm *SlotManager) SuspendAll() {
	sm.eachSlot(func(slot *ExecutionSlot) {
		slot.mu.Lock()
		defer slot.mu.Unlock()
		if slot.active && !slot.suspended {
			if slot.processHandle != nil {
				if err := slot.processHandle.Suspend(); err != nil {
					sm.logger.Warn("failed to suspend process", "slot", slot.ID, "error", err)
				} else {
					slot.suspended = true
					slot.pausedAt = time.Now()
				}
			} else {
				// Active but no process handle yet: a task resumed via re-execution is
				// marked active before its process spawns. Defer the suspend so it is
				// applied the instant the handle is registered (attachProcessHandle);
				// otherwise the process runs unfrozen through the whole window.
				slot.suspendPending = true
			}
		}
	})
}

// eachSlot runs fn for every slot at once and waits for all of them.
func (sm *SlotManager) eachSlot(fn func(*ExecutionSlot)) {
	var wg sync.WaitGroup
	for _, slot := range sm.slots {
		wg.Add(1)
		go func(slot *ExecutionSlot) {
			defer wg.Done()
			fn(slot)
		}(slot)
	}
	wg.Wait()
}

// ResumeAll unfreezes all suspended slot processes, in parallel, except a
// task the volunteer suspended on its own: that one stays frozen until they
// resume it.
func (sm *SlotManager) ResumeAll() {
	sm.eachSlot(func(slot *ExecutionSlot) {
		slot.mu.Lock()
		defer slot.mu.Unlock()
		// Cancel any suspend that was deferred while the handle was missing: the window
		// reopened before the process ever registered its handle, so it should run.
		slot.suspendPending = false
		if slot.userSuspended {
			return
		}
		if slot.active && slot.processHandle != nil && slot.suspended {
			// Accumulate pause duration before resuming.
			if !slot.pausedAt.IsZero() {
				slot.totalPausedDur += time.Since(slot.pausedAt)
				slot.pausedAt = time.Time{}
			}
			if err := slot.processHandle.Resume(); err != nil {
				if sm.shuttingDown.Load() {
					// The shutdown resume is best-effort: each executor's cancel path
					// unpauses and stops its own container concurrently, so "not
					// paused" / "no such container" here means that cleanup already
					// won the race — a success, not the engine-corruption-looking
					// failure the WARN read as (TB-29).
					sm.logger.Info("resume at shutdown skipped (already cleaned up by its executor)", "slot", slot.ID, "error", err)
				} else {
					sm.logger.Warn("failed to resume process", "slot", slot.ID, "error", err)
				}
			} else {
				slot.suspended = false
			}
		}
	})
}

// SetProcessHandle stores a process handle on a slot for suspend/resume.
func (sm *SlotManager) SetProcessHandle(slotID int, handle ProcessHandle) {
	if slotID < 0 || slotID >= len(sm.slots) {
		return
	}
	sm.attachProcessHandle(sm.slots[slotID], handle)
}

// attachProcessHandle stores a process handle on a slot and, if a suspend was
// deferred while the slot had no handle (suspendPending), applies it immediately.
// All handle registration — the runtime's PIDCallback/ContainerIDCallback and the
// orphan-resume SetProcessHandle path — flows through here, so a handle that
// appears after a one-shot SuspendAll (e.g. a re-executed task resumed into an
// already-inactive schedule window) is frozen the moment it exists rather than
// running on unsuspended. Best-effort: a failed suspend is logged and the pending
// flag cleared, matching SuspendAll's behavior.
func (sm *SlotManager) attachProcessHandle(slot *ExecutionSlot, handle ProcessHandle) {
	slot.mu.Lock()
	defer slot.mu.Unlock()
	slot.processHandle = handle
	if handle == nil || !slot.suspendPending || slot.suspended {
		slot.suspendPending = false
		return
	}
	if err := handle.Suspend(); err != nil {
		sm.logger.Warn("failed to apply deferred suspend on handle registration",
			"slot", slot.ID, "error", err)
	} else {
		slot.suspended = true
		slot.pausedAt = time.Now()
	}
	slot.suspendPending = false
}

// persistedTask is the common snapshot for a crash or a graceful shutdown.
// The caller holds slot.mu.
func (slot *ExecutionSlot) persistedTask() PersistedTask {
	pt := PersistedTask{
		WorkUnitID:             slot.wu.ID,
		LeafID:                 slot.wu.LeafID,
		ServerGRPCAddress:      slot.conn.Config.GRPCAddress,
		ServerName:             slot.conn.Name,
		VolunteerID:            slot.conn.VolunteerID,
		RuntimeName:            slot.wu.Runtime,
		WorkDir:                slot.prep.WorkDir,
		BinaryPath:             slot.prep.BinaryPath,
		InputPath:              slot.prep.InputPath,
		CodeArtifactURL:        slot.wu.CodeArtifactURL,
		ParametersJSON:         slot.wu.ParametersJSON,
		DeadlineSeconds:        slot.wu.DeadlineSeconds,
		EnvVars:                slot.wu.EnvVars,
		ExecutionSpec:          slot.wu.ExecutionSpec,
		RscFpopsEst:            slot.wu.RscFpopsEst,
		VizBundlePath:          slot.prep.VizBundlePath,
		StartedAt:              slot.originalStartedAt,
		ElapsedAccruedSeconds:  int64(slot.sessionElapsed().Seconds()),
		PausedAccruedSeconds:   int64(slot.sessionPaused().Seconds()),
		CPUGrantCores:          slot.wu.CPUGrant.Cores,
		CheckpointIntervalSecs: slot.wu.CheckpointIntervalSeconds,
	}
	if slot.checkpoint != nil {
		pt.CheckpointSequence = slot.checkpoint.Sequence()
	}
	// A native slot's card is on record from its reservation on, before
	// there is a process to name.
	if nr, ok := slot.rt.(*runtime.NativeRuntime); ok && slot.wu.ExecutionSpec.GPURequired {
		pt.GPUDeviceID, pt.GPUGrantMB = nr.GPUGrant(slot.wu.ID)
	}
	if cr, ok := slot.rt.(*runtime.ContainerRuntime); ok && slot.wu.ExecutionSpec.GPURequired {
		owner := cr.EngineID()
		pt.GPUEngine = &owner
		pt.GPUDeviceID = cr.GPUDeviceID(slot.wu.ID)
		pt.ContainerID = slot.prep.OrphanContainerID
	}
	if slot.processHandle != nil {
		pt.PID = slot.processHandle.PID()
		if pt.PID > 0 {
			pt.PIDStart = slot.workerStart
		}
		if h, ok := slot.processHandle.(*containerProcessHandle); ok {
			pt.ContainerID = h.ContainerID()
		}
	}
	return pt
}

// GetActivePersistableTasks returns PersistedTask data for all currently active
// slots. Called after every task start/completion to keep active-tasks.json
// up to date — no graceful shutdown needed for persistence.
func (sm *SlotManager) GetActivePersistableTasks() []PersistedTask {
	var tasks []PersistedTask
	for _, slot := range sm.slots {
		slot.mu.Lock()
		if slot.active && slot.wu != nil && slot.prep != nil && slot.conn != nil {
			tasks = append(tasks, slot.persistedTask())
		}
		slot.mu.Unlock()
	}
	return tasks
}

// GetPreservedTasks returns persisted task info for any slots that preserved
// their work directories during shutdown (instead of cleaning up).
func (sm *SlotManager) GetPreservedTasks() []PersistedTask {
	var tasks []PersistedTask
	for _, slot := range sm.slots {
		slot.mu.Lock()
		if slot.preserved != nil {
			tasks = append(tasks, *slot.preserved)
		}
		slot.mu.Unlock()
	}
	return tasks
}

// SuspendSlot suspends a single slot identified by work unit ID, at the
// volunteer's request: it stays suspended until they resume it, whatever
// automatic pause comes and goes meanwhile. A task an automatic pause has
// already frozen is simply marked.
func (sm *SlotManager) SuspendSlot(workUnitID string) error {
	for _, slot := range sm.slots {
		slot.mu.Lock()
		if slot.active && slot.wu != nil && slot.wu.ID == workUnitID {
			if slot.userSuspended {
				slot.mu.Unlock()
				return ErrTaskAlreadySuspended
			}
			if !slot.suspended {
				if slot.processHandle != nil {
					if err := slot.processHandle.Suspend(); err != nil {
						slot.mu.Unlock()
						return err
					}
				}
				slot.suspended = true
				slot.pausedAt = time.Now()
			}
			slot.userSuspended = true
			slot.mu.Unlock()
			return nil
		}
		slot.mu.Unlock()
	}
	return ErrTaskNotFound
}

// EndUserSuspend ends the volunteer's suspension of a task without resuming
// it: an automatic pause holds the rest of the work, and its end resumes this
// task with the others.
func (sm *SlotManager) EndUserSuspend(workUnitID string) error {
	for _, slot := range sm.slots {
		slot.mu.Lock()
		if slot.active && slot.wu != nil && slot.wu.ID == workUnitID {
			defer slot.mu.Unlock()
			if !slot.suspended || !slot.userSuspended {
				return ErrTaskNotSuspended
			}
			slot.userSuspended = false
			return nil
		}
		slot.mu.Unlock()
	}
	return ErrTaskNotFound
}

// ResumeSlot resumes a single slot the volunteer suspended, identified by work
// unit ID.
func (sm *SlotManager) ResumeSlot(workUnitID string) error {
	for _, slot := range sm.slots {
		slot.mu.Lock()
		if slot.active && slot.wu != nil && slot.wu.ID == workUnitID {
			if !slot.suspended || !slot.userSuspended {
				slot.mu.Unlock()
				return ErrTaskNotSuspended
			}
			slot.userSuspended = false
			// Accumulate pause duration before resuming.
			if !slot.pausedAt.IsZero() {
				slot.totalPausedDur += time.Since(slot.pausedAt)
				slot.pausedAt = time.Time{}
			}
			if slot.processHandle != nil {
				if err := slot.processHandle.Resume(); err != nil {
					slot.mu.Unlock()
					return err
				}
			}
			slot.suspended = false
			slot.mu.Unlock()
			return nil
		}
		slot.mu.Unlock()
	}
	return ErrTaskNotFound
}

// RestartSlot stops the task running the unit so that it runs again from the
// start (RestartTask): its run is cancelled — the process or container is
// stopped — and its work dir kept, and the slot's result carries Restart for
// the daemon to put the unit back in the buffer. A task still in its
// run-start is refused (ErrTaskStarting); asking twice is harmless.
func (sm *SlotManager) RestartSlot(workUnitID string) error {
	for _, slot := range sm.slots {
		slot.mu.Lock()
		if slot.active && slot.wu != nil && slot.wu.ID == workUnitID {
			defer slot.mu.Unlock()
			if !slot.executing || slot.cancel == nil {
				return ErrTaskStarting
			}
			if !slot.restart {
				slot.restart = true
				slot.cancel()
			}
			return nil
		}
		slot.mu.Unlock()
	}
	return ErrTaskNotFound
}

// AbortSlot cancels a single slot identified by work unit ID, killing its process.
func (sm *SlotManager) AbortSlot(workUnitID string) error {
	for _, slot := range sm.slots {
		slot.mu.Lock()
		if slot.active && slot.wu != nil && slot.wu.ID == workUnitID {
			if slot.cancel != nil {
				slot.cancel()
			}
			slot.mu.Unlock()
			return nil
		}
		slot.mu.Unlock()
	}
	return ErrTaskNotFound
}

type slotProcess struct {
	unit   string
	handle ProcessHandle
}

// nativeGPUProcesses lists the processes of the active native GPU slots.
func (sm *SlotManager) nativeGPUProcesses() []slotProcess {
	var out []slotProcess
	for _, slot := range sm.slots {
		slot.mu.Lock()
		if _, native := slot.rt.(*runtime.NativeRuntime); native && slot.active && slot.wu != nil &&
			slot.wu.ExecutionSpec.GPURequired && slot.processHandle != nil && slot.processHandle.PID() > 0 {
			out = append(out, slotProcess{unit: slot.wu.ID, handle: slot.processHandle})
		}
		slot.mu.Unlock()
	}
	return out
}

// stopSlotProcess kills a slot's native process and reports whether its
// exit was seen. A resumed worker is reached through its opened handle; a
// process this daemon started is its child, whose PID is not reused before
// its slot has waited for it.
func stopSlotProcess(h ProcessHandle) bool {
	ctx, cancel := context.WithTimeout(context.Background(), savedWorkerExitWait+time.Second)
	defer cancel()
	if p, ok := h.(*savedProcess); ok {
		return p.stop(ctx, 0) == nil
	}
	w, err := openWorkerOSHandle(h.PID())
	if err != nil {
		return !isProcessAlive(h.PID())
	}
	defer w.close()
	_ = w.signal(signalKill)
	poll := time.NewTicker(20 * time.Millisecond)
	defer poll.Stop()
	for w.alive() {
		select {
		case <-ctx.Done():
			return false
		case <-poll.C:
		}
	}
	return true
}

// Size is the number of execution slots in the pool.
func (sm *SlotManager) Size() int {
	return len(sm.slots)
}
