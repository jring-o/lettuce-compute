package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	goruntime "runtime"
	"sync/atomic"
	"testing"
	"time"

	lettucev1 "github.com/lettuce-compute/infrastructure/proto/lettuce/v1"
	"github.com/lettuce-compute/volunteer-cli/internal/runtime"
)

// These tests hold the client to one rule: a GPU stays reserved for the
// worker that holds it until the client has seen that worker exit, or the
// engine has confirmed its container is gone. The workers are real test
// processes or mock containers; the cards and the head are simulated.

// reapOnExit collects the test child's exit status as soon as it exits, as
// the system does for a worker whose daemon is gone. Until then a killed
// Unix child stays a zombie that still answers to its PID.
func (sc *spinChild) reapOnExit() {
	go func() { _, _ = sc.cmd.Process.Wait() }()
}

// failStops makes every signal sent to a saved worker fail until the
// returned function restores them.
func failStops(t *testing.T) (restore func()) {
	t.Helper()
	orig := stopProcessFunc
	stopProcessFunc = func(int) error { return errors.New("simulated failure to signal the worker") }
	restore = func() { stopProcessFunc = orig }
	t.Cleanup(restore)
	return restore
}

// savedNativeWorker writes the record of a frozen native GPU worker, a live
// test child, the way a previous session saved it.
func savedNativeWorker(t *testing.T) (*Daemon, *mockClient, *runtime.NativeRuntime, PersistedTask, *spinChild) {
	t.Helper()
	d, mc, nr, task := savedGPUFixture(t)
	child := startSpinChild(t)
	child.reapOnExit()
	task.PID, task.BinaryPath, task.WorkDir = child.pid, child.cmd.Path, filepath.Dir(child.spinFile)
	task.GPUDeviceID, task.GPUGrantMB = "nvidia:GPU-large", 32768
	task.StartedAt = time.Now().Add(-time.Minute)
	if err := NewNativeProcessHandle(child.pid).Suspend(); err != nil {
		t.Fatal(err)
	}
	if !child.frozen(70 * time.Millisecond) {
		t.Fatal("test worker did not stop")
	}
	return d, mc, nr, task, child
}

// grantTo reports the card a new native task for spec would be given now.
func grantTo(t *testing.T, nr *runtime.NativeRuntime, spec runtime.ExecutionSpec) string {
	t.Helper()
	next := &runtime.WorkUnit{ID: "c3333333-3333-3333-3333-333333333333", Runtime: runtime.RuntimeNative, ExecutionSpec: spec}
	release, err := runtime.ReserveGPU(t.Context(), nr, next, &runtime.PrepareResult{})
	if err != nil {
		return ""
	}
	id, _ := nr.GPUGrant(next.ID)
	release()
	return id
}

// savedUnit reports whether the active-task file names unit.
func savedUnit(t *testing.T, dir, unit string) bool {
	t.Helper()
	state, err := LoadActiveState(dir)
	if err != nil {
		t.Fatal(err)
	}
	if state == nil {
		return false
	}
	for _, pt := range state.Tasks {
		if pt.WorkUnitID == unit {
			return true
		}
	}
	return false
}

// awaitGone waits for a test child to exit.
func awaitGone(child *spinChild, limit time.Duration) bool {
	for deadline := time.Now().Add(limit); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if !isProcessAliveFunc(child.pid) {
			return true
		}
	}
	return false
}

// A native GPU worker saved by an earlier session keeps its card until its
// exit is seen, however its slot ends or however the startup passes it by,
// and the card is usable again once the worker has exited.
func TestResumedNativeGPUWorkerKeepsCardUntilExit(t *testing.T) {
	for _, tc := range []struct {
		mode       string
		failedStop bool // every signal to the worker fails
		held       bool // the worker survives, so its card must stay reserved
	}{
		{mode: "uninterrupted", held: true},
		{mode: "restart"},
		{mode: "restart", failedStop: true, held: true},
		{mode: "abort"},
		{mode: "abort", failedStop: true, held: true},
		{mode: "refused start", failedStop: true, held: true},
		{mode: "last slot taken", failedStop: true, held: true},
		{mode: "unverifiable identity", held: true},
	} {
		name := tc.mode
		if tc.failedStop {
			name += " with failed stop"
		}
		t.Run(name, func(t *testing.T) {
			d, mc, nr, task, child := savedNativeWorker(t)
			restoreStops := func() {}
			if tc.failedStop {
				restoreStops = failStops(t)
			}
			// The first start request is the resumed worker's own. Later ones
			// are new runs: record the card each would get, and refuse them.
			var later atomic.Bool
			grants := make(chan string, 8)
			mc.startWorkFn = func(_ context.Context, req *lettucev1.StartWorkRequest) (*lettucev1.StartWorkResponse, error) {
				if !later.Load() {
					return &lettucev1.StartWorkResponse{Ok: tc.mode != "refused start"}, nil
				}
				id, _ := nr.GPUGrant(req.WorkUnitId)
				select {
				case grants <- id:
				default:
				}
				return &lettucev1.StartWorkResponse{Ok: false}, nil
			}
			switch tc.mode {
			case "last slot taken":
				d.slotManager = NewSlotManager(1, d.logger)
				d.slotManager.AvailableSlotID()
			case "unverifiable identity":
				// The binary the record names has been replaced since.
				task.BinaryPath += ".replaced"
			}
			writeSavedGPU(t, activeTasksPath(d.cfg.DataDir), task)
			ctx, cancel := context.WithCancel(t.Context())
			defer func() { cancel(); d.slotManager.StopAll() }()
			d.resumePersistedTasks(ctx)

			switch tc.mode {
			case "uninterrupted", "restart", "abort":
				if !child.advanced(2 * time.Second) {
					t.Fatal("verified worker was not resumed")
				}
			}
			switch tc.mode {
			case "restart":
				if err := d.RestartTask(task.WorkUnitID); err != nil {
					t.Fatal(err)
				}
			case "abort":
				if err := d.AbortTask(task.WorkUnitID); err != nil {
					t.Fatal(err)
				}
			}
			switch tc.mode {
			case "restart", "abort", "refused start":
				select {
				case res := <-d.slotManager.results:
					d.handleSlotResult(ctx, res)
				case <-time.After(5 * time.Second):
					t.Fatal("slot did not end")
				}
			}
			d.persistActiveTasks()
			d.retryGPUCleanup(ctx)

			later.Store(true)
			d.fillSlots(ctx)
			granted := ""
			select {
			case granted = <-grants:
			case <-time.After(300 * time.Millisecond):
			}
			if granted == "" {
				granted = grantTo(t, nr, task.ExecutionSpec)
			}
			alive := isProcessAliveFunc(child.pid)
			if alive && granted == task.GPUDeviceID {
				t.Fatalf("%s granted to a new task while the earlier worker still runs (pending cleanups %d, record kept %t)",
					granted, len(d.pendingGPURetirements()), savedUnit(t, d.cfg.DataDir, task.WorkUnitID))
			}
			if !tc.held {
				if alive {
					t.Fatal("stopped worker is still running")
				}
				if granted != task.GPUDeviceID {
					t.Fatalf("card not reusable after the worker's exit: granted %q", granted)
				}
				return
			}
			if !alive {
				t.Fatal("worker stopped although every signal failed or was not allowed")
			}
			if !savedUnit(t, d.cfg.DataDir, task.WorkUnitID) {
				t.Fatal("the running worker's record was dropped from disk")
			}
			if tc.mode == "uninterrupted" {
				if !child.advanced(time.Second) {
					t.Fatal("resumed worker stopped advancing")
				}
				return
			}
			if tc.mode != "refused start" && tc.mode != "restart" && tc.mode != "abort" && !child.frozen(70*time.Millisecond) {
				t.Fatal("a worker the client did not resume was woken")
			}

			// Once the worker can be stopped, or exits by itself, the card
			// becomes usable without a restart.
			if tc.mode == "unverifiable identity" {
				if err := child.cmd.Process.Kill(); err != nil {
					t.Fatal(err)
				}
				if !awaitGone(child, 3*time.Second) {
					t.Fatal("test worker did not exit")
				}
			}
			restoreStops()
			for i := 0; i < 5 && grantTo(t, nr, task.ExecutionSpec) == ""; i++ {
				d.retryGPUCleanup(ctx)
			}
			if !awaitGone(child, 3*time.Second) {
				t.Fatal("worker still running after cleanup")
			}
			if got := grantTo(t, nr, task.ExecutionSpec); got != task.GPUDeviceID {
				t.Fatalf("card still reserved after the worker exited: granted %q, pending %d", got, len(d.pendingGPURetirements()))
			}
			if savedUnit(t, d.cfg.DataDir, task.WorkUnitID) {
				t.Fatal("the exited worker's record is still on disk")
			}
		})
	}
}

// A worker that cannot be stopped keeps its card through a restart, and
// through another restart while that cleanup is still pending.
func TestNativeGPUCleanupSurvivesSecondRestart(t *testing.T) {
	d, _, _, task, child := savedNativeWorker(t)
	restoreStops := failStops(t)
	d.slotManager = NewSlotManager(1, d.logger)
	d.slotManager.AvailableSlotID() // no slot to resume it in
	writeSavedGPU(t, activeTasksPath(d.cfg.DataDir), task)
	d.resumePersistedTasks(t.Context())

	var last *Daemon
	var lastClient *mockClient
	var lastNative *runtime.NativeRuntime
	for restart := 1; restart <= 2; restart++ {
		dn, mcn, nrn, _ := savedGPUFixture(t)
		dn.cfg.DataDir = d.cfg.DataDir
		dn.resumePersistedTasks(t.Context())
		dn.retryGPUCleanup(t.Context())
		if got := grantTo(t, nrn, task.ExecutionSpec); got != "" {
			t.Fatalf("restart %d granted %s while the earlier worker still runs", restart, got)
		}
		if !savedUnit(t, d.cfg.DataDir, task.WorkUnitID) {
			t.Fatalf("restart %d dropped the record of a worker it could not stop", restart)
		}
		if !child.frozen(70 * time.Millisecond) {
			t.Fatalf("restart %d woke the worker", restart)
		}
		last, lastClient, lastNative = dn, mcn, nrn
	}

	restoreStops()
	for i := 0; i < 5 && grantTo(t, lastNative, task.ExecutionSpec) == ""; i++ {
		last.retryGPUCleanup(t.Context())
	}
	if !awaitGone(child, 3*time.Second) {
		t.Fatal("worker survived its cleanup")
	}
	if got := grantTo(t, lastNative, task.ExecutionSpec); got != task.GPUDeviceID {
		t.Fatalf("card still reserved after confirmed exit: granted %q", got)
	}
	if savedUnit(t, d.cfg.DataDir, task.WorkUnitID) || lastClient.abandonCalls != 1 {
		t.Fatalf("cleanup left the record or returned the unit %d times", lastClient.abandonCalls)
	}
}

// A resumed worker that finishes by itself frees its card for the next task.
func TestNativeGPUCardReusableAfterWorkerExits(t *testing.T) {
	d, _, nr, task, child := savedNativeWorker(t)
	writeSavedGPU(t, activeTasksPath(d.cfg.DataDir), task)
	ctx, cancel := context.WithCancel(t.Context())
	defer func() { cancel(); d.slotManager.StopAll() }()
	d.resumePersistedTasks(ctx)
	if !child.advanced(2 * time.Second) {
		t.Fatal("worker was not resumed")
	}
	if got := grantTo(t, nr, task.ExecutionSpec); got != "" {
		t.Fatalf("running worker's card granted to %s", got)
	}
	if err := os.WriteFile(filepath.Join(task.WorkDir, "output.dat"), []byte("done"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := child.cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	select {
	case res := <-d.slotManager.results:
		if res.Err != nil {
			t.Fatalf("finished worker reported %v", res.Err)
		}
		d.handleSlotResult(ctx, res)
	case <-time.After(5 * time.Second):
		t.Fatal("exit was not observed")
	}
	if got := grantTo(t, nr, task.ExecutionSpec); got != task.GPUDeviceID {
		t.Fatalf("card not reusable after the worker exited: granted %q", got)
	}
}

// A saved PID now held by a process that started at another time is not the
// worker: it is never woken or signalled, and it holds no card.
func TestReusedPIDIsNeitherSignalledNorHoldsCard(t *testing.T) {
	d, mc, nr, task, child := savedNativeWorker(t)
	mc.startWorkFn = func(context.Context, *lettucev1.StartWorkRequest) (*lettucev1.StartWorkResponse, error) {
		return &lettucev1.StartWorkResponse{Ok: false}, nil
	}
	task.WorkDir = filepath.Join(task.WorkDir, "removed") // nothing left to run again
	data, err := json.Marshal(PersistedState{Tasks: []PersistedTask{task}, SavedAt: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	var obj map[string]any
	if err := json.Unmarshal(data, &obj); err != nil {
		t.Fatal(err)
	}
	// The session that saved this record saw another process under the PID.
	obj["tasks"].([]any)[0].(map[string]any)["pid_start"] = "1"
	if data, err = json.Marshal(obj); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(activeTasksPath(d.cfg.DataDir), data, 0600); err != nil {
		t.Fatal(err)
	}
	d.resumePersistedTasks(t.Context())
	d.slotManager.StopAll()
	d.retryGPUCleanup(t.Context())
	if !child.frozen(150 * time.Millisecond) {
		t.Fatal("woke a process that only shares the saved worker's PID")
	}
	if got := grantTo(t, nr, task.ExecutionSpec); got != task.GPUDeviceID || len(d.pendingGPURetirements()) != 0 {
		t.Fatalf("a reused PID holds the card: granted %q, pending %d", got, len(d.pendingGPURetirements()))
	}
}

// blockActiveFile makes every later write of the active-task file fail on
// any platform: the file is replaced by a directory that is not empty. A
// save racing with the swap can put the file back once; a directory, once
// in place, cannot be replaced by one.
func blockActiveFile(dir string) error {
	path := activeTasksPath(dir)
	var err error
	for range 50 {
		if err = os.Remove(path); err != nil && !os.IsNotExist(err) {
			time.Sleep(10 * time.Millisecond)
			continue
		}
		if err = os.MkdirAll(filepath.Join(path, "blocked"), 0700); err == nil {
			return nil
		}
		time.Sleep(10 * time.Millisecond)
	}
	return err
}

// queueNativeGPUTask buffers a native GPU task whose executable is this test
// binary acting as a counter, like startSpinChild's.
func queueNativeGPUTask(t *testing.T, d *Daemon, nr *runtime.NativeRuntime, task PersistedTask) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(exe)
	if err != nil {
		t.Fatal(err)
	}
	h := sha256.New()
	_, err = io.Copy(h, f)
	f.Close()
	if err != nil {
		t.Fatal(err)
	}
	key := goruntime.GOOS + "_" + goruntime.GOARCH
	spec := task.ExecutionSpec
	spec.Binaries = map[string]string{key: "https://example.org/worker"}
	spec.BinaryChecksums = map[string]string{key: hex.EncodeToString(h.Sum(nil))}
	workDir := t.TempDir()
	counter := filepath.Join(workDir, "counter")
	item := &PreFetchItem{
		WU: &runtime.WorkUnit{
			ID: task.WorkUnitID, LeafID: task.LeafID, Runtime: runtime.RuntimeNative, ExecutionSpec: spec,
			EnvVars: map[string]string{spinChildEnv: counter}, DeadlineSeconds: 3600,
		},
		Prep:      &runtime.PrepareResult{BinaryPath: exe, WorkDir: workDir},
		Runtime:   nr,
		Conn:      d.multiClient.Servers()[0],
		WUResp:    &lettucev1.WorkUnitAssignment{},
		FetchedAt: time.Now(),
	}
	if err := d.prefetchQueue.Push(item); err != nil {
		t.Fatal(err)
	}
	return counter
}

func counterSize(path string) int64 {
	if fi, err := os.Stat(path); err == nil {
		return fi.Size()
	}
	return 0
}

func counterAdvances(path string, limit time.Duration) bool {
	start := counterSize(path)
	for deadline := time.Now().Add(limit); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if counterSize(path) > start {
			return true
		}
	}
	return false
}

// A GPU task does not launch unless the record of its card is on disk.
func TestGPUTaskNotLaunchedWithoutRecord(t *testing.T) {
	t.Run("container", func(t *testing.T) {
		d, mc, nr, task, engine, _ := savedContainer(t, "running")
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
		if d.prefetchQueue.Len() != 1 {
			t.Fatal("missing buffered task")
		}
		if err := blockActiveFile(d.cfg.DataDir); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer func() { cancel(); d.slotManager.StopAll() }()
		d.fillSlots(ctx)
		select {
		case <-engine.waiting:
			t.Fatal("GPU container launched although its record could not be written")
		case <-time.After(time.Second):
		}
		if engine.created != 0 || mc.abandonCalls != 1 || !mc.lastAbandonReq.GetUnrunGiveback() {
			t.Fatalf("created %d containers, returned the unit %d times", engine.created, mc.abandonCalls)
		}
		if got := grantTo(t, nr, task.ExecutionSpec); got != "nvidia:GPU-large" {
			t.Fatalf("refused start kept the card: granted %q", got)
		}
	})
	t.Run("native", func(t *testing.T) {
		d, mc, nr, task := savedGPUFixture(t)
		counter := queueNativeGPUTask(t, d, nr, task)
		if err := blockActiveFile(d.cfg.DataDir); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer func() { cancel(); d.slotManager.StopAll() }()
		d.fillSlots(ctx)
		if counterAdvances(counter, time.Second) || mc.startWorkCalls != 0 {
			t.Fatal("GPU process launched although its record could not be written")
		}
		if mc.abandonCalls != 1 {
			t.Fatalf("returned the unit %d times", mc.abandonCalls)
		}
		if got := grantTo(t, nr, task.ExecutionSpec); got != "nvidia:GPU-large" {
			t.Fatalf("refused start kept the card: granted %q", got)
		}
	})
}

// Once a native GPU worker runs, the record on disk names its PID and card,
// so a crash at any later moment leaves the next launch able to keep the
// card. A worker whose PID cannot be recorded is stopped at once.
func TestNativeGPUWorkerRecordedWhileItRuns(t *testing.T) {
	t.Run("crash after launch", func(t *testing.T) {
		d, _, nr, task := savedGPUFixture(t)
		counter := queueNativeGPUTask(t, d, nr, task)
		ctx, cancel := context.WithCancel(t.Context())
		defer func() { cancel(); d.slotManager.StopAll() }()
		d.fillSlots(ctx)
		if !counterAdvances(counter, 5*time.Second) {
			t.Fatal("worker did not start")
		}
		var pid int
		for _, cur := range d.slotManager.GetCurrentTasks(nil) {
			pid = cur.ProcessID
		}
		var rec *PersistedTask
		for deadline := time.Now().Add(2 * time.Second); rec == nil && time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
			state, err := LoadActiveState(d.cfg.DataDir)
			if err != nil || state == nil {
				continue
			}
			for i := range state.Tasks {
				if pt := state.Tasks[i]; pt.WorkUnitID == task.WorkUnitID && pt.PID == pid && pid > 0 && pt.GPUDeviceID == "nvidia:GPU-large" {
					rec = &state.Tasks[i]
				}
			}
		}
		if rec == nil {
			state, _ := LoadActiveState(d.cfg.DataDir)
			t.Fatalf("worker %d runs on nvidia:GPU-large without a record of it on disk: %+v", pid, state)
		}

		// A crash now leaves only that record behind.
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
		defer func() { cancel2(); d2.slotManager.StopAll() }()
		d2.resumePersistedTasks(ctx2)
		if got := grantTo(t, nr2, task.ExecutionSpec); got != "" && counterAdvances(counter, 200*time.Millisecond) {
			t.Fatalf("after the crash %s was granted while the worker still runs", got)
		}
		adopted := false
		for _, cur := range d2.slotManager.GetCurrentTasks(nil) {
			adopted = adopted || (cur.WorkUnitID == task.WorkUnitID && cur.ProcessID == pid)
		}
		if !adopted && counterAdvances(counter, 200*time.Millisecond) {
			t.Fatal("after the crash the unit was started again beside its running worker")
		}
		close(hold)
	})
	t.Run("record cannot be written", func(t *testing.T) {
		d, mc, nr, task := savedGPUFixture(t)
		counter := queueNativeGPUTask(t, d, nr, task)
		blocked := make(chan error, 1)
		mc.startWorkFn = func(context.Context, *lettucev1.StartWorkRequest) (*lettucev1.StartWorkResponse, error) {
			blocked <- blockActiveFile(d.cfg.DataDir)
			return &lettucev1.StartWorkResponse{Ok: true}, nil
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer func() { cancel(); d.slotManager.StopAll() }()
		d.fillSlots(ctx)
		select {
		case res := <-d.slotManager.results:
			if res.Err == nil {
				t.Fatal("unrecorded worker reported success")
			}
			d.handleSlotResult(ctx, res)
		case <-time.After(5 * time.Second):
			t.Fatal("worker kept running although its record could not be written")
		}
		if err := <-blocked; err != nil {
			t.Fatal(err)
		}
		if counterAdvances(counter, 200*time.Millisecond) {
			t.Fatal("unrecorded worker is still running")
		}
		if mc.abandonCalls != 1 {
			t.Fatalf("returned the unit %d times", mc.abandonCalls)
		}
		if got := grantTo(t, nr, task.ExecutionSpec); got != "nvidia:GPU-large" {
			t.Fatalf("stopped worker kept the card: granted %q", got)
		}
	})
}

// A container the engine still runs with a GPU keeps that card even when no
// saved task names it, across another restart, until removal is confirmed.
func TestUnrecordedGPUContainerKeepsCardUntilRemoved(t *testing.T) {
	d, mc, nr, task, engine, cr := savedContainer(t, "running")
	engine.fail = true
	// The saved file names only an unrelated task: the container's own
	// record never reached the disk.
	other := PersistedTask{WorkUnitID: "b2222222-2222-2222-2222-222222222222", RuntimeName: runtime.RuntimeNative,
		ServerGRPCAddress: task.ServerGRPCAddress, WorkDir: filepath.Join(task.WorkDir, "gone")}
	if err := SaveActiveState(d.cfg.DataDir, []PersistedTask{other}); err != nil {
		t.Fatal(err)
	}
	d.resumePersistedTasks(t.Context())
	d.resumePrefetchBuffer(t.Context())
	d.gcOrphanedWorkDirs()
	cr.ReapStrandedContainers(t.Context(), d.ownedWorkUnitIDs())
	d.retryGPUCleanup(t.Context())
	if got := grantTo(t, nr, task.ExecutionSpec); got != "" {
		t.Fatalf("%s granted while an unrecorded GPU container still runs (%d listed)", got, len(engine.listed))
	}
	if !savedUnit(t, d.cfg.DataDir, task.WorkUnitID) {
		t.Fatal("no record of the unrecorded container's card after startup")
	}

	// Another restart while removal still fails.
	d2, mc2, nr2, _ := savedGPUFixture(t)
	d2.cfg.DataDir = d.cfg.DataDir
	engine.install(d2, "docker")
	d2.resumePersistedTasks(t.Context())
	d2.retryGPUCleanup(t.Context())
	if got := grantTo(t, nr2, task.ExecutionSpec); got != "" {
		t.Fatalf("second restart granted %s while the container still runs", got)
	}

	engine.fail = false
	d2.retryGPUCleanup(t.Context())
	if len(engine.listed) != 0 {
		t.Fatal("container was not removed")
	}
	if got := grantTo(t, nr2, task.ExecutionSpec); got != "nvidia:GPU-large" {
		t.Fatalf("card still reserved after confirmed removal: granted %q", got)
	}
	if savedUnit(t, d.cfg.DataDir, task.WorkUnitID) || mc.abandonCalls+mc2.abandonCalls != 0 {
		t.Fatal("confirmed removal left a record, or returned a unit this volunteer never held")
	}
}
