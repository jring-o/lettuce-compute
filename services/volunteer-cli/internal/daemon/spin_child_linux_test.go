package daemon

import (
	"time"

	"golang.org/x/sys/unix"
)

// SIGSTOP is asynchronous. WSTOPPED observes the completed group stop,
// and WNOWAIT leaves it available for the check at the end of the window.
func waitSpinStop(pid int, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		var info unix.Siginfo
		err := unix.Waitid(unix.P_PID, pid, &info, unix.WSTOPPED|unix.WNOHANG|unix.WNOWAIT, nil)
		if err != nil && err != unix.EINTR {
			return false
		}
		if info.Signo == int32(unix.SIGCHLD) {
			return true
		}
		if !time.Now().Before(deadline) {
			return false
		}
		time.Sleep(15 * time.Millisecond)
	}
}
