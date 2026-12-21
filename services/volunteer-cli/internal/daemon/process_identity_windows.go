package daemon

import (
	"golang.org/x/sys/windows"
	"time"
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
