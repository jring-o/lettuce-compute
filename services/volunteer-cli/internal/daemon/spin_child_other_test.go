//go:build !linux

package daemon

import "time"

// Without Linux waitid, check liveness at both ends of the counter window.
func waitSpinStop(pid int, _ time.Duration) bool {
	return IsProcessRunning(pid)
}
