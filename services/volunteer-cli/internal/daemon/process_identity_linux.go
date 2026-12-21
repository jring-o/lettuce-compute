package daemon

import (
	"strconv"
	"time"
)

// Native workers run inside their unit-specific work directory. A different
// task using the same cached binary must not satisfy this check.
func processMatchesTask(pt PersistedTask, _ time.Time) bool {
	dir := "/proc/" + strconv.Itoa(pt.PID)
	return sameFileAt(dir+"/exe", pt.BinaryPath) && sameFileAt(dir+"/cwd", pt.WorkDir)
}
