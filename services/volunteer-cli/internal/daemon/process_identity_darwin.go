package daemon

import (
	"bytes"
	"time"

	"golang.org/x/sys/unix"
)

func processMatchesTask(pt PersistedTask, savedAt time.Time) bool {
	info, err := unix.SysctlKinfoProc("kern.proc.pid", pt.PID)
	if err != nil || info == nil {
		return false
	}
	start := time.Unix(info.Proc.P_starttime.Unix())
	if start.Before(pt.StartedAt) || start.After(savedAt) {
		return false
	}
	// KERN_PROCARGS2 starts with a 32-bit argc, then the executable path.
	raw, err := unix.SysctlRaw("kern.procargs2", pt.PID)
	if err != nil || len(raw) <= 4 {
		return false
	}
	end := bytes.IndexByte(raw[4:], 0)
	return end > 0 && sameFileAt(string(raw[4:4+end]), pt.BinaryPath)
}
