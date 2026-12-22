package daemon

import (
	"testing"
	"time"
)

// Windows keeps an exited process openable while any handle to it is open,
// as this daemon's own is while it waits for a stopped worker to exit.
func TestExitedProcessWithOpenHandleIsNotAlive(t *testing.T) {
	child := startSpinChild(t)
	if !isProcessAlive(child.pid) {
		t.Fatal("running child reported as exited")
	}
	if err := child.cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	// The child's handle stays open: this test has not waited for it.
	for deadline := time.Now().Add(3 * time.Second); isProcessAlive(child.pid); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("killed child still reported as running while a handle to it is open")
		}
	}
}
