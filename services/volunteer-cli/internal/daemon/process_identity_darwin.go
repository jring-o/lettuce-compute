package daemon

import (
	"bytes"
	"fmt"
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

// processStartToken is the start time the kernel recorded for the process.
// A later process given the same PID has a different one.
func processStartToken(pid int) (string, error) {
	tv, err := processStartTimeval(pid)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%d.%06d", tv.Sec, tv.Usec), nil
}

// processStartTime is the wall-clock time at which the process started, as
// the system recorded it then.
func processStartTime(pid int) (time.Time, error) {
	tv, err := processStartTimeval(pid)
	if err != nil {
		return time.Time{}, err
	}
	return time.Unix(tv.Unix()), nil
}

func processStartTimeval(pid int) (unix.Timeval, error) {
	info, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil {
		return unix.Timeval{}, err
	}
	if info == nil || int(info.Proc.P_pid) != pid {
		return unix.Timeval{}, fmt.Errorf("no process %d", pid)
	}
	return info.Proc.P_starttime, nil
}
