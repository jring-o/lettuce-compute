//go:build !windows && !darwin && !linux

package daemon

import "time"

func processMatchesTask(PersistedTask, time.Time) bool { return false }
