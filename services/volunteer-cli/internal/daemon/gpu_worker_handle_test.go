package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	lettucev1 "github.com/lettuce-compute/infrastructure/proto/lettuce/v1"
	"github.com/lettuce-compute/volunteer-cli/internal/runtime"
)

// These tests follow a saved native worker through the ways its slot or its
// record can outlive it: its PID passing to another process, a record that
// predates start times, suspend-and-quit during a launch, the deadline, a
// shutdown and restart, and withdrawn trust.

// A resumed worker's exit is seen even once its PID answers as a live
// process again, as it does after another process has taken it.
func TestResumedWorkerExitSeenWhenItsPIDIsReused(t *testing.T) {
	for _, gpu := range []bool{true, false} {
		name := map[bool]string{true: "GPU", false: "CPU"}[gpu]
		t.Run(name, func(t *testing.T) {
			d, _, nr, task, child := savedNativeWorker(t)
			if !gpu {
				task.ExecutionSpec.GPURequired, task.ExecutionSpec.GPUType = false, ""
				task.GPUDeviceID, task.GPUGrantMB = "", 0
			}
			writeSavedGPU(t, activeTasksPath(d.cfg.DataDir), task)
			ctx, cancel := context.WithCancel(t.Context())
			defer func() { cancel(); d.slotManager.StopAll() }()
			d.resumePersistedTasks(ctx)
			if !child.advanced(2 * time.Second) {
				t.Fatal("worker was not resumed")
			}
			wpid := child.pid
			orig := isProcessAliveFunc
			isProcessAliveFunc = func(pid int) bool { return pid == wpid || orig(pid) }
			defer func() { isProcessAliveFunc = orig }()
			if err := child.cmd.Process.Kill(); err != nil {
				t.Fatal(err)
			}
			select {
			case res := <-d.slotManager.results:
				d.handleSlotResult(ctx, res)
			case <-time.After(5 * time.Second):
				t.Fatal("the slot still supervises a PID its worker no longer holds")
			}
			if gpu {
				if got := grantTo(t, nr, task.ExecutionSpec); got != task.GPUDeviceID {
					t.Fatalf("exited worker's card still held: granted %q", got)
				}
			}
		})
	}
}

// A record without a start time, from a client that did not save one, names
// a PID that now belongs to a process started after the record was saved.
// That process is not the worker: it is not signalled and holds no card.
func TestUnstampedRecordPIDTakenAfterSaveHoldsNothing(t *testing.T) {
	for _, device := range []string{"nvidia:GPU-large", ""} {
		name := "card named"
		if device == "" {
			name = "no card named"
		}
		t.Run(name, func(t *testing.T) {
			d, _, nr, task := savedGPUFixture(t)
			later := startSpinChild(t)
			old := filepath.Join(t.TempDir(), "worker.exe")
			if err := os.WriteFile(old, []byte("old worker"), 0700); err != nil {
				t.Fatal(err)
			}
			task.PID, task.BinaryPath = later.pid, old
			task.GPUDeviceID, task.GPUGrantMB = device, 32768
			task.StartedAt = time.Now().Add(-2 * time.Hour)
			data, err := json.Marshal(PersistedState{SavedAt: time.Now().Add(-time.Hour), Tasks: []PersistedTask{task}})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(activeTasksPath(d.cfg.DataDir), data, 0600); err != nil {
				t.Fatal(err)
			}
			d.resumePersistedTasks(t.Context())
			d.slotManager.StopAll()
			d.retryGPUCleanup(t.Context())
			for _, spec := range []runtime.ExecutionSpec{task.ExecutionSpec, {GPURequired: true, GPUComputeCapability: "7.5"}} {
				if got := grantTo(t, nr, spec); got == "" {
					t.Fatalf("a process started after the record was saved holds a card (pending %d)", len(d.pendingGPURetirements()))
				}
			}
			if !later.advanced(time.Second) {
				t.Fatal("the process that took the PID was signalled")
			}
		})
	}
}

// Suspend-and-quit while a native GPU process has just started, before its
// slot has saved the PID: the quit records the worker and leaves it frozen,
// so the next launch keeps its card.
func TestSuspendAndQuitDuringLaunchRecordsWorker(t *testing.T) {
	d, _, nr, task := savedGPUFixture(t)
	counter := queueNativeGPUTask(t, d, nr, task)
	started := make(chan int, 1)
	gate := make(chan struct{})
	opened := false
	open := func() {
		if !opened {
			opened = true
			close(gate)
		}
	}
	// The process-start hook holds the launch at the point between the
	// process starting and its slot saving the PID.
	nr.SetProcessNotifier(func(pid int, _ int, _ runtime.CPUGrant) (func(), error) {
		started <- pid
		<-gate
		return nil, nil
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer func() { open(); cancel(); d.slotManager.StopAll() }()
	d.fillSlots(ctx)
	var pid int
	select {
	case pid = <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("worker did not start")
	}
	restoreExit := SetOsExitFunc(func(int) {})
	defer restoreExit()
	d.SuspendAndQuit()

	// The daemon would be gone now: look at what it left.
	recorded := false
	if state, _ := LoadActiveState(d.cfg.DataDir); state != nil {
		for _, pt := range state.Tasks {
			recorded = recorded || (pt.WorkUnitID == task.WorkUnitID && pt.PID == pid && pt.GPUDeviceID == "nvidia:GPU-large")
		}
	}
	if counterAdvances(counter, 300*time.Millisecond) {
		t.Fatalf("suspend-and-quit left the starting worker running (recorded %t)", recorded)
	}
	if !recorded {
		t.Fatal("suspend-and-quit saved no record of the starting worker's PID and card")
	}
	d2, mc2, nr2, _ := savedGPUFixture(t)
	d2.cfg.DataDir = d.cfg.DataDir
	hold := make(chan struct{})
	mc2.startWorkFn = func(ctx context.Context, _ *lettucev1.StartWorkRequest) (*lettucev1.StartWorkResponse, error) {
		select {
		case <-hold:
		case <-ctx.Done():
		}
		return &lettucev1.StartWorkResponse{Ok: false}, nil
	}
	ctx2, cancel2 := context.WithCancel(t.Context())
	defer func() { close(hold); cancel2(); d2.slotManager.StopAll() }()
	d2.resumePersistedTasks(ctx2)
	if got := grantTo(t, nr2, task.ExecutionSpec); got != "" {
		t.Fatalf("the next launch granted %s while the saved worker still exists", got)
	}
}

// A native start that comes after suspend-and-quit has begun is held back:
// the task is saved with its work directory, any checkpoint in it survives,
// and the leaf is not charged with a failure.
func TestStartDuringQuitIsSavedForNextLaunch(t *testing.T) {
	d, mc, nr, task := savedGPUFixture(t)
	d.leafFailures = newLeafFailureTracker(nil)
	workDir := filepath.Dir(queueNativeGPUTask(t, d, nr, task))
	checkpoint := filepath.Join(workDir, "checkpoint", "state")
	if err := os.MkdirAll(filepath.Dir(checkpoint), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(checkpoint, []byte("progress"), 0o600); err != nil {
		t.Fatal(err)
	}
	mc.abandonFn = func(context.Context, *lettucev1.AbandonWorkUnitRequest) (*lettucev1.AbandonWorkUnitResponse, error) {
		t.Error("the unit was handed back")
		return &lettucev1.AbandonWorkUnitResponse{}, nil
	}
	d.launchMu.Lock()
	d.quitting = true
	d.launchMu.Unlock()

	ctx, cancel := context.WithCancel(t.Context())
	defer func() { cancel(); d.slotManager.StopAll() }()
	d.fillSlots(ctx)
	// The log is opened just before the start, so the start is attempted
	// within the time a result is waited for.
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(filepath.Join(workDir, "execution.log")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the task did not reach its start")
		}
	}
	select {
	case result := <-d.slotManager.results:
		d.handleSlotResult(t.Context(), result)
	case <-time.After(2 * time.Second):
	}
	restoreExit := SetOsExitFunc(func(int) {})
	defer restoreExit()
	d.SuspendAndQuit()

	// The daemon would be gone now: look at what it left.
	if got := len(d.leafFailures.Snapshot()); got != 0 {
		t.Error("the held start counted as a failure of the leaf")
	}
	if data, err := os.ReadFile(checkpoint); err != nil || string(data) != "progress" {
		t.Errorf("the task's checkpoint was lost: %q, %v", data, err)
	}
	if !savedUnit(t, d.cfg.DataDir, task.WorkUnitID) {
		t.Error("the task is missing from the saved list")
	}
}

// A resumed worker that outlives its deadline is stopped; its card waits
// for the confirmed exit.
func TestResumedWorkerDeadlineKeepsCardUntilExit(t *testing.T) {
	for _, failedStop := range []bool{false, true} {
		t.Run(map[bool]string{false: "stop works", true: "stop fails"}[failedStop], func(t *testing.T) {
			d, _, nr, task, child := savedNativeWorker(t)
			task.DeadlineSeconds = 2
			restoreStops := func() {}
			if failedStop {
				restoreStops = failStops(t)
			}
			writeSavedGPU(t, activeTasksPath(d.cfg.DataDir), task)
			ctx, cancel := context.WithCancel(t.Context())
			defer func() { cancel(); d.slotManager.StopAll() }()
			d.resumePersistedTasks(ctx)
			if !child.advanced(2 * time.Second) {
				t.Fatal("worker was not resumed")
			}
			select {
			case res := <-d.slotManager.results:
				d.handleSlotResult(ctx, res)
			case <-time.After(20 * time.Second):
				t.Fatal("the deadline did not end the slot")
			}
			d.persistActiveTasks()
			d.retryGPUCleanup(ctx)
			checkHeldUntilExit(t, d, nr, task, child, failedStop, restoreStops)
		})
	}
}

// A shutdown while a resumed worker runs, then a restart: the next launch
// never gives the card to anyone while that worker lives.
func TestResumedWorkerShutdownThenRestart(t *testing.T) {
	for _, failedStop := range []bool{false, true} {
		t.Run(map[bool]string{false: "stop works", true: "stop fails"}[failedStop], func(t *testing.T) {
			d, _, _, task, child := savedNativeWorker(t)
			restoreStops := func() {}
			if failedStop {
				restoreStops = failStops(t)
			}
			writeSavedGPU(t, activeTasksPath(d.cfg.DataDir), task)
			ctx, cancel := context.WithCancel(t.Context())
			d.resumePersistedTasks(ctx)
			if !child.advanced(2 * time.Second) {
				t.Fatal("worker was not resumed")
			}
			// The daemon's exit path: mark the shutdown, cancel, wait for the
			// slots, then save the preserved tasks with the pending cleanups.
			d.slotManager.SetShuttingDown()
			cancel()
			d.slotManager.StopAll()
			for {
				res, ok := d.slotManager.TryGetResult()
				if !ok {
					break
				}
				d.handleSlotResult(context.Background(), res)
			}
			if err := SaveActiveState(d.cfg.DataDir, d.withGPURetirements(d.slotManager.GetPreservedTasks())); err != nil {
				t.Fatal(err)
			}

			d2, mc2, nr2, _ := savedGPUFixture(t)
			d2.cfg.DataDir = d.cfg.DataDir
			grants := make(chan string, 1)
			mc2.startWorkFn = func(_ context.Context, req *lettucev1.StartWorkRequest) (*lettucev1.StartWorkResponse, error) {
				id, _ := nr2.GPUGrant(req.WorkUnitId)
				select {
				case grants <- id:
				default:
				}
				return &lettucev1.StartWorkResponse{Ok: false}, nil
			}
			d2.resumePersistedTasks(t.Context())
			rerun := ""
			select {
			case rerun = <-grants:
			case <-time.After(time.Second):
			}
			d2.slotManager.StopAll()
			d2.retryGPUCleanup(t.Context())
			if isProcessAliveFunc(child.pid) && rerun == task.GPUDeviceID {
				t.Fatal("after the restart the unit ran again on the card of its running worker")
			}
			checkHeldUntilExit(t, d2, nr2, task, child, failedStop, restoreStops)
		})
	}
}

// Withdrawn trust for a saved native GPU worker: it is not resumed, and its
// card stays reserved until it has been stopped.
func TestTrustWithdrawnNativeGPUWorkerKeepsCardUntilExit(t *testing.T) {
	for _, failedStop := range []bool{false, true} {
		t.Run(map[bool]string{false: "stop works", true: "stop fails"}[failedStop], func(t *testing.T) {
			d, _, nr, task, child := savedNativeWorker(t)
			restoreStops := func() {}
			if failedStop {
				restoreStops = failStops(t)
			}
			d.multiClient.Servers()[0].Config.TrustedRuntimes = []string{"CONTAINER"}
			writeSavedGPU(t, activeTasksPath(d.cfg.DataDir), task)
			d.resumePersistedTasks(t.Context())
			d.slotManager.StopAll()
			d.retryGPUCleanup(t.Context())
			if failedStop && !child.frozen(70*time.Millisecond) {
				t.Fatal("a worker whose trust was withdrawn was woken")
			}
			checkHeldUntilExit(t, d, nr, task, child, failedStop, restoreStops)
		})
	}
}

// checkHeldUntilExit asserts that the worker's card is reserved exactly
// while the worker lives, and that it frees once the worker can be stopped.
func checkHeldUntilExit(t *testing.T, d *Daemon, nr *runtime.NativeRuntime, task PersistedTask, child *spinChild, failedStop bool, restoreStops func()) {
	t.Helper()
	alive := isProcessAliveFunc(child.pid)
	granted := grantTo(t, nr, task.ExecutionSpec)
	if alive && granted == task.GPUDeviceID {
		t.Fatalf("card granted while the worker still runs (pending %d)", len(d.pendingGPURetirements()))
	}
	if !failedStop {
		if alive || granted != task.GPUDeviceID {
			t.Fatalf("worker alive %t after a working stop, card granted %q", alive, granted)
		}
		return
	}
	if !alive {
		t.Fatal("worker exited although every signal failed")
	}
	if !savedUnit(t, d.cfg.DataDir, task.WorkUnitID) {
		t.Fatal("the running worker's record was dropped from disk")
	}
	restoreStops()
	for i := 0; i < 5 && grantTo(t, nr, task.ExecutionSpec) == ""; i++ {
		d.retryGPUCleanup(t.Context())
	}
	if !awaitGone(child, 3*time.Second) {
		t.Fatal("worker survived its cleanup")
	}
	if got := grantTo(t, nr, task.ExecutionSpec); got != task.GPUDeviceID {
		t.Fatalf("card still reserved after the worker exited: granted %q", got)
	}
}

// hungEngine accepts requests but never answers a container listing.
type hungEngine struct{ *restartEngine }

func (hungEngine) ContainerList(ctx context.Context, _ string) ([]runtime.ContainerSummary, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// A container engine that does not answer cannot hold up startup: a saved
// task without a GPU is resumed all the same.
func TestStartupResumesTasksWhileEngineHangs(t *testing.T) {
	d, mc, _, _, engine, _ := savedContainer(t, "running")
	cr := runtime.NewContainerRuntimeWithClient(d.cfg.DataDir, d.logger, hungEngine{engine})
	cr.SetBackend(runtime.BackendDocker)
	cr.SetEngine("docker")
	d.wireGPUReservations(cr)
	d.runtimeRegistry.Register(cr)
	d.runtimeRegistry.Register(&mockRuntime{canHandle: true, name: "native"})
	srv := d.multiClient.Servers()[0]
	if err := SaveActiveState(d.cfg.DataDir, []PersistedTask{{
		WorkUnitID: "cpu-task", LeafID: "leaf-1", RuntimeName: "native", WorkDir: t.TempDir(),
		ServerGRPCAddress: srv.Config.GRPCAddress, VolunteerID: srv.VolunteerID, StartedAt: time.Now(),
	}}); err != nil {
		t.Fatal(err)
	}
	started := make(chan string, 1)
	mc.startWorkFn = func(_ context.Context, req *lettucev1.StartWorkRequest) (*lettucev1.StartWorkResponse, error) {
		select {
		case started <- req.WorkUnitId:
		default:
		}
		return &lettucev1.StartWorkResponse{Ok: false}, nil
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer func() { cancel(); d.slotManager.StopAll() }()
	begin := time.Now()
	d.resumePersistedTasks(ctx)
	took := time.Since(begin)
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatalf("the saved task did not resume (startup took %v)", took.Round(10*time.Millisecond))
	}
	if took > 5*time.Second {
		t.Fatalf("startup waited %v for an engine that does not answer", took.Round(10*time.Millisecond))
	}
}

// recordingGroup is a process group that only records what it was asked.
type recordingGroup struct {
	ProcessGroup
	released, terminated bool
}

func (g *recordingGroup) Add(int) error    { return nil }
func (g *recordingGroup) ReleaseChildren() { g.released = true }
func (g *recordingGroup) Terminate()       { g.terminated = true }

// exited reports whether pid has exited, counting a child not yet waited
// for as exited.
func exited(pid int) bool {
	if !isProcessAliveFunc(pid) {
		return true
	}
	stat, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if err != nil {
		return false
	}
	end := bytes.LastIndexByte(stat, ')')
	return end > 0 && len(stat) > end+2 && stat[end+2] == 'Z'
}

// If suspend-and-quit cannot save, only a GPU worker the file on disk does
// not name is stopped. A task without a GPU stays frozen, as it would have
// been saved, and the others are left to survive the quit.
func TestFailedQuitSaveStopsOnlyUnrecordedGPUWorkers(t *testing.T) {
	d, mc, nr, task := savedGPUFixture(t)
	group := &recordingGroup{}
	d.processGroup = group
	// A worker without a GPU, resumed from an earlier session.
	cpu := startSpinChild(t)
	cpu.reapOnExit()
	if err := NewNativeProcessHandle(cpu.pid).Suspend(); err != nil {
		t.Fatal(err)
	}
	srv := d.multiClient.Servers()[0]
	saved := PersistedTask{WorkUnitID: "b2222222-2222-2222-2222-222222222222", LeafID: "leaf", RuntimeName: "native",
		ServerGRPCAddress: srv.Config.GRPCAddress, VolunteerID: srv.VolunteerID,
		PID: cpu.pid, BinaryPath: cpu.cmd.Path, WorkDir: filepath.Dir(cpu.spinFile), StartedAt: time.Now().Add(-time.Minute)}
	if err := SaveActiveState(d.cfg.DataDir, []PersistedTask{saved}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	d.resumePersistedTasks(ctx)
	if !cpu.advanced(2 * time.Second) {
		t.Fatal("worker without a GPU was not resumed")
	}
	// A GPU worker that has just started; its PID is not on disk yet.
	counter := queueNativeGPUTask(t, d, nr, task)
	started := make(chan int, 1)
	gate := make(chan struct{})
	nr.SetProcessNotifier(func(pid int, _ int, _ runtime.CPUGrant) (func(), error) {
		started <- pid
		<-gate
		return nil, nil
	})
	gateOpen := false
	defer func() {
		if !gateOpen {
			close(gate)
		}
		d.slotManager.ResumeAll()
		cancel()
		d.slotManager.StopAll()
	}()
	d.fillSlots(ctx)
	var gpuPID int
	select {
	case gpuPID = <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("GPU worker did not start")
	}
	if !counterAdvances(counter, 3*time.Second) {
		t.Fatal("GPU worker is not running")
	}
	if err := blockActiveFile(d.cfg.DataDir); err != nil {
		t.Fatal(err)
	}
	restoreExit := SetOsExitFunc(func(int) {})
	defer restoreExit()
	d.SuspendAndQuit()
	gpuGone := exited(gpuPID)
	cpuAlive := isProcessAliveFunc(cpu.pid) && !exited(cpu.pid)
	close(gate)
	gateOpen = true
	t.Logf("GPU worker exited=%t; worker without a GPU alive=%t; group released=%t terminated=%t; abandons=%d",
		gpuGone, cpuAlive, group.released, group.terminated, mc.abandonCalls)
	if !gpuGone {
		t.Error("a GPU worker the saved file does not name survived the quit")
	}
	if group.terminated || !group.released {
		t.Error("the quit ended every task instead of only the unrecorded GPU worker")
	}
	if !cpuAlive || counterAdvances(cpu.spinFile, 200*time.Millisecond) {
		t.Error("the worker without a GPU did not stay frozen")
	}
}

// A save refused for a moment, as when another program holds the file
// open on Windows, is tried again before a GPU start is given up.
func TestGPUStartOutlastsBriefSaveRefusal(t *testing.T) {
	d, _, _, task, engine, _ := savedContainer(t, "running")
	task.ContainerID, task.GPUEngine = "", nil
	task.ExecutionSpec.Image = "test-image:1"
	engine.listed = nil
	for _, sub := range []string{"input", "output", "checkpoint"} {
		if err := os.MkdirAll(filepath.Join(task.WorkDir, sub), 0700); err != nil {
			t.Fatal(err)
		}
	}
	writeSavedGPU(t, bufferedTasksPath(d.cfg.DataDir), task)
	d.resumePrefetchBuffer(t.Context())
	if err := blockActiveFile(d.cfg.DataDir); err != nil {
		t.Fatal(err)
	}
	go func() {
		time.Sleep(300 * time.Millisecond)
		_ = os.RemoveAll(activeTasksPath(d.cfg.DataDir))
	}()
	ctx, cancel := context.WithCancel(t.Context())
	defer func() { cancel(); d.slotManager.StopAll() }()
	d.fillSlots(ctx)
	select {
	case <-engine.waiting:
	case <-time.After(5 * time.Second):
		t.Fatal("a save refused for 300 ms ended the GPU start")
	}
	if !savedUnit(t, d.cfg.DataDir, task.WorkUnitID) {
		t.Fatal("the GPU task launched without its record on disk")
	}
}
