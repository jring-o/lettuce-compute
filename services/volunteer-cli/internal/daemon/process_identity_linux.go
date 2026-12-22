package daemon

import (
	"errors"
	"os"
	"strconv"
	"strings"
	"time"
)

// Native workers run inside their unit-specific work directory. A different
// task using the same cached binary must not satisfy this check.
func processMatchesTask(pt PersistedTask, _ time.Time) bool {
	dir := "/proc/" + strconv.Itoa(pt.PID)
	return sameFileAt(dir+"/exe", pt.BinaryPath) && sameFileAt(dir+"/cwd", pt.WorkDir)
}

// processStartToken combines the boot with the process's start time in clock
// ticks since that boot. A later process given the same PID, in this boot or
// another, has a different one.
func processStartToken(pid int) (string, error) {
	stat, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return "", err
	}
	ticks, err := statStartTicks(stat)
	if err != nil {
		return "", err
	}
	boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(boot)) + "/" + ticks, nil
}

// linuxUserHZ is the clock-tick rate of /proc/<pid>/stat, fixed at 100 by
// the kernel's user ABI on every architecture Go supports.
const linuxUserHZ = 100

// processStartTime is the wall-clock time at which the process started:
// the boot time the kernel reports now plus the process's start in ticks
// since boot. A later change of the system clock moves it by the same amount.
func processStartTime(pid int) (time.Time, error) {
	stat, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return time.Time{}, err
	}
	raw, err := statStartTicks(stat)
	if err != nil {
		return time.Time{}, err
	}
	ticks, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return time.Time{}, err
	}
	all, err := os.ReadFile("/proc/stat")
	if err != nil {
		return time.Time{}, err
	}
	for _, line := range strings.Split(string(all), "\n") {
		if rest, ok := strings.CutPrefix(line, "btime "); ok {
			boot, err := strconv.ParseInt(strings.TrimSpace(rest), 10, 64)
			if err != nil {
				return time.Time{}, err
			}
			return time.Unix(boot, 0).Add(time.Duration(ticks) * (time.Second / linuxUserHZ)), nil
		}
	}
	return time.Time{}, errors.New("no boot time in /proc/stat")
}
