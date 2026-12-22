package daemon

import (
	"os"
	"testing"
	"time"
)

func TestStatStartTicksSkipsCommandName(t *testing.T) {
	// The command name in parentheses may itself contain spaces and ')'.
	stat := []byte("4242 (spin ) child) S 1 4242 4242 0 -1 4194560 100 0 0 0 1 2 0 0 20 0 1 0 987654 1000 10 18446744073709551615")
	got, err := statStartTicks(stat)
	if err != nil || got != "987654" {
		t.Fatalf("start ticks %q, %v", got, err)
	}
	if _, err := statStartTicks([]byte("4242 (truncated) S 1 2")); err == nil {
		t.Fatal("accepted a short status line")
	}
}

func TestSavedWorkerIdentityUsesStartToken(t *testing.T) {
	child := startSpinChild(t)
	start, err := processStartFunc(child.pid)
	if err != nil {
		t.Skipf("no process start time on this platform: %v", err)
	}
	pt := PersistedTask{PID: child.pid, PIDStart: start}
	if got := identifySavedWorker(pt, time.Now()); got != workerVerified {
		t.Fatalf("own worker identified as %v", got)
	}
	pt.PIDStart = start + "0"
	if got := identifySavedWorker(pt, time.Now()); got != workerGone {
		t.Fatalf("a process with another start time identified as %v", got)
	}
	// Without a token, a mismatched binary proves nothing either way.
	pt.PIDStart, pt.BinaryPath = "", os.DevNull
	if got := identifySavedWorker(pt, time.Now()); got != workerUnverified {
		t.Fatalf("unmatched legacy record identified as %v", got)
	}
}
