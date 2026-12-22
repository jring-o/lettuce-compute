package daemon

import (
	"fmt"
	"strconv"
	"time"

	"golang.org/x/sys/windows"
)

func processMatchesTask(pt PersistedTask, savedAt time.Time) bool {
	if uint64(pt.PID) > uint64(^uint32(0)) {
		return false
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pt.PID))
	if err != nil {
		return false
	}
	defer windows.CloseHandle(h)
	var created, exited, kernel, user windows.Filetime
	if windows.GetProcessTimes(h, &created, &exited, &kernel, &user) != nil {
		return false
	}
	start := time.Unix(0, created.Nanoseconds())
	if start.Before(pt.StartedAt) || start.After(savedAt) {
		return false
	}
	buf := make([]uint16, 32768)
	size := uint32(len(buf))
	if windows.QueryFullProcessImageName(h, 0, &buf[0], &size) != nil {
		return false
	}
	return sameFileAt(windows.UTF16ToString(buf[:size]), pt.BinaryPath)
}

// processStartToken is the creation time the kernel recorded for the
// process. A later process given the same PID has a different one.
func processStartToken(pid int) (string, error) {
	created, err := processCreated(pid)
	if err != nil {
		return "", err
	}
	return strconv.FormatInt(created, 10), nil
}

// processStartTime is the wall-clock time at which the process was created,
// as the system recorded it then.
func processStartTime(pid int) (time.Time, error) {
	created, err := processCreated(pid)
	if err != nil {
		return time.Time{}, err
	}
	return time.Unix(0, created), nil
}

func processCreated(pid int) (int64, error) {
	if pid <= 0 || uint64(pid) > uint64(^uint32(0)) {
		return 0, fmt.Errorf("invalid pid %d", pid)
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return 0, err
	}
	defer windows.CloseHandle(h)
	return handleCreated(h)
}

func handleCreated(h windows.Handle) (int64, error) {
	var created, exited, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(h, &created, &exited, &kernel, &user); err != nil {
		return 0, err
	}
	return created.Nanoseconds(), nil
}
