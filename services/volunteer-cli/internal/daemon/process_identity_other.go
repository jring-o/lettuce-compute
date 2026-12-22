//go:build !windows && !darwin && !linux

package daemon

import (
	"errors"
	"time"
)

func processMatchesTask(PersistedTask, time.Time) bool { return false }

func processStartToken(int) (string, error) {
	return "", errors.New("process start time is not available on this platform")
}

func processStartTime(int) (time.Time, error) {
	return time.Time{}, errors.New("process start time is not available on this platform")
}
