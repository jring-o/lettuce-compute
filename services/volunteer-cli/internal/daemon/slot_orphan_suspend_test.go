package daemon

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/lettuce-compute/volunteer-cli/internal/config"
	"github.com/lettuce-compute/volunteer-cli/internal/resource"
)

// spinChild is a real, long-lived child process used to verify OS-level
// suspend/resume. It records liveness by writing an increasing counter to a file
// (see runSpinChild in test_main_test.go), so the parent can observe whether the
// process is making progress or has been frozen.
type spinChild struct {
	t        *testing.T
	cmd      *exec.Cmd
	pid      int
	spinFile string
}

func startSpinChild(t *testing.T) *spinChild {
	t.Helper()
	spinFile := filepath.Join(t.TempDir(), "counter")
	cmd := exec.Command(os.Args[0])
	cmd.Dir = filepath.Dir(spinFile)
	cmd.Env = append(os.Environ(), spinChildEnv+"="+spinFile)
	if err := cmd.Start(); err != nil {
		t.Fatalf("spawn spin child: %v", err)
	}
	sc := &spinChild{t: t, cmd: cmd, pid: cmd.Process.Pid, spinFile: spinFile}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
	})
	if !sc.advanced(2 * time.Second) {
		t.Fatalf("spin child never advanced its counter; cannot run reproduction")
	}
	return sc
}

// Wait for a readable sample. An absent or unreadable file is never a
// baseline from which a stationary counter can appear to advance.
func (sc *spinChild) read(deadline time.Time) (int64, bool) {
	for {
		if fi, err := os.Stat(sc.spinFile); err == nil && fi.Size() > 0 {
			return fi.Size(), true
		}
		if !time.Now().Before(deadline) {
			return 0, false
		}
		time.Sleep(15 * time.Millisecond)
	}
}

// advanced reports whether the counter strictly increases within timeout.
func (sc *spinChild) advanced(timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	start, ok := sc.read(deadline)
	if !ok {
		return false
	}
	for time.Now().Before(deadline) {
		time.Sleep(15 * time.Millisecond)
		if n, ok := sc.read(deadline); ok && n > start {
			return true
		}
	}
	return false
}

// Give SIGSTOP time to take effect before starting the full observation
// window. Never reset the baseline if the child advances during the window.
func (sc *spinChild) frozen(window time.Duration) bool {
	if sc.pid <= 0 || !waitSpinStop(sc.pid, 2*time.Second) {
		return false
	}
	a, ok := sc.read(time.Now().Add(2 * time.Second))
	if !ok {
		return false
	}
	time.Sleep(window)
	b, ok := sc.read(time.Now().Add(2 * time.Second))
	return ok && a == b && waitSpinStop(sc.pid, 0)
}

func TestSpinChildFrozenRejectsExitedProcess(t *testing.T) {
	child := startSpinChild(t)
	if err := child.cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if _, err := child.cmd.Process.Wait(); err != nil {
		t.Fatal(err)
	}
	if child.frozen(150 * time.Millisecond) {
		t.Fatal("stale counter from an exited child passed the suspension check")
	}
}

// daemonForOrphan builds a daemon wired enough to drive resumePersistedTasks against
// a single native orphan, the test child, and persists that task with the
// binary and work directory that identify the child as the saved worker.
func daemonForOrphan(t *testing.T, child *spinChild) (*Daemon, context.Context, context.CancelFunc) {
	t.Helper()
	mc := &mockClient{} // StartWork defaults to {Ok: true}
	d := newTestDaemon(mc, &mockRuntime{canHandle: true, name: "native"})
	d.cfg.DataDir = t.TempDir()
	d.slotManager = NewSlotManager(2, d.logger)
	d.runtimeRegistry = NewRuntimeRegistry()
	d.runtimeRegistry.Register(&mockRuntime{canHandle: true, name: "native"})

	srv := d.multiClient.Servers()[0]
	pt := PersistedTask{
		WorkUnitID:        "wu-orphan",
		LeafID:            "leaf-1",
		ServerGRPCAddress: srv.Config.GRPCAddress, // empty for the default test conn
		ServerName:        srv.Name,
		VolunteerID:       srv.VolunteerID,
		RuntimeName:       "native",
		WorkDir:           filepath.Dir(child.spinFile),
		BinaryPath:        child.cmd.Path,
		PID:               child.pid,
		StartedAt:         time.Now().Add(-time.Minute),
	}
	if err := SaveActiveState(d.cfg.DataDir, []PersistedTask{pt}); err != nil {
		t.Fatalf("SaveActiveState: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	return d, ctx, cancel
}

func orphanTask(d *Daemon) (CurrentTask, bool) {
	for _, task := range d.slotManager.GetCurrentTasks(nil) {
		if task.WorkUnitID == "wu-orphan" {
			return task, true
		}
	}
	return CurrentTask{}, false
}

// TestResumedOrphan_CoveredBySuspendAll reproduces the alpha-tester report that a
// work unit resumed from a previous daemon session (an "orphan" process re-adopted
// by PID) ignores pause signals. It drives the REAL resumePersistedTasks path with a
// REAL child process and asserts that, after resume, SuspendAll both marks the slot
// suspended and actually freezes the underlying OS process.
//
// Lifecycle mirrored: a prior session froze the process (suspend-and-quit), the
// daemon restarts, resumePersistedTasks resumes+adopts it, then a pause arrives and
// SuspendAll must re-freeze it. This guards the handle wiring in resumePersistedTasks
// (SetProcessHandle): without it the slot has no process handle and SuspendAll skips
// the resumed task entirely.
func TestResumedOrphan_CoveredBySuspendAll(t *testing.T) {
	child := startSpinChild(t)

	// Freeze the child — stands in for the previous session's suspend-and-quit.
	priorHandle := NewNativeProcessHandle(child.pid)
	if err := priorHandle.Suspend(); err != nil {
		t.Skipf("cannot suspend a process on this platform/runner: %v", err)
	}
	if !child.frozen(200 * time.Millisecond) {
		t.Fatalf("child did not freeze after Suspend(); platform suspend unreliable here")
	}

	d, ctx, cancel := daemonForOrphan(t, child)
	defer cancel()

	// Resume: should unfreeze, adopt into a slot, and wire a suspendable handle.
	d.resumePersistedTasks(ctx)
	if !child.advanced(2 * time.Second) {
		t.Fatalf("child did not resume running after resumePersistedTasks; orphan not adopted")
	}
	task, ok := orphanTask(d)
	if !ok {
		t.Fatalf("resumed orphan is not an active slot task")
	}
	if task.ProcessID != child.pid {
		t.Errorf("orphan slot ProcessID = %d, want child pid %d (no handle wired)", task.ProcessID, child.pid)
	}

	// A pause arrives: SuspendAll must freeze the resumed orphan.
	d.slotManager.SuspendAll()

	if task, _ := orphanTask(d); !task.Suspended {
		t.Errorf("BUG: resumed orphan NOT marked suspended by SuspendAll (handle missing)")
	}
	if !child.frozen(300 * time.Millisecond) {
		t.Errorf("BUG: resumed orphan kept running after SuspendAll (pause/schedule violated)")
	}

	d.slotManager.ResumeAll()
	if !child.advanced(2 * time.Second) {
		t.Error("resumed orphan did not advance after ResumeAll")
	}
}

// TestResumedOrphan_SuspendedByScheduleGate covers the real defect behind the report:
// a task resumed from a previous session keeps running through a scheduled OFF window.
// The schedule gate blocks NEW slot-filling but, before the fix, did not freeze a
// slot that was already running from resume — so the resumed task executed for the
// whole off-schedule window. waitForScheduleActive must suspend it while the schedule
// is inactive and resume it when the window reopens.
func TestResumedOrphan_SuspendedByScheduleGate(t *testing.T) {
	child := startSpinChild(t)

	priorHandle := NewNativeProcessHandle(child.pid)
	if err := priorHandle.Suspend(); err != nil {
		t.Skipf("cannot suspend a process on this platform/runner: %v", err)
	}
	if !child.frozen(200 * time.Millisecond) {
		t.Fatalf("child did not freeze after Suspend(); platform suspend unreliable here")
	}

	d, ctx, cancel := daemonForOrphan(t, child)
	defer cancel()

	// Schedule is INACTIVE right now: WHEN_IDLE with the machine reported as not idle.
	sched := resource.NewScheduler(&config.Scheduling{Mode: "WHEN_IDLE", IdleThresholdMins: 60}, d.logger)
	sched.SetIdleFunc(func() (int, error) { return 0, nil }) // 0s idle < threshold -> ShouldRun()=false
	d.scheduler = sched
	if d.scheduler.ShouldRun() {
		t.Fatal("test setup: scheduler should be inactive")
	}

	// Resume the orphan; it starts running again.
	d.resumePersistedTasks(ctx)
	if !child.advanced(2 * time.Second) {
		t.Fatalf("child did not resume running after resumePersistedTasks")
	}

	// Enter the schedule gate while inactive (it blocks until active or ctx ends).
	gateCtx, gateCancel := context.WithCancel(context.Background())
	done := make(chan bool, 1)
	go func() { done <- d.waitForScheduleActive(gateCtx) }()

	// THE FIX: while parked at the inactive schedule gate, the resumed orphan must be
	// frozen — both marked suspended and actually not advancing.
	deadline := time.Now().Add(2 * time.Second)
	var marked bool
	for time.Now().Before(deadline) {
		if task, ok := orphanTask(d); ok && task.Suspended {
			marked = true
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !marked {
		t.Errorf("BUG: resumed orphan NOT suspended while schedule is inactive")
	}
	if !child.frozen(300 * time.Millisecond) {
		t.Errorf("BUG: resumed orphan kept running through the off-schedule window")
	}

	// End the wait (cancel stands in for ctx shutdown). The gate must resume the
	// process on its way out so the shutdown path can reap it (suspend/resume stays
	// balanced).
	gateCancel()
	if got := <-done; got {
		t.Errorf("waitForScheduleActive returned true after cancellation, want false")
	}
	if !child.advanced(2 * time.Second) {
		t.Errorf("schedule gate left the orphan frozen after returning (unbalanced suspend)")
	}
}
