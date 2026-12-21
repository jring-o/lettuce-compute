package daemon

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/lettuce-compute/volunteer-cli/internal/runtime"
)

// A cache name can be replaced while a native task still has a hard link
// to old bytes. A missing link (including direct-path fallback) provides no
// evidence of the old binding, so require a fresh execution in that case.
func nativeArtifactLinksCurrent(dataDir, workDir string, files []runtime.SharedArtifact) bool {
	paths, err := runtime.ResolveCachedArtifactPaths(dataDir, files)
	if err != nil {
		return false
	}
	for name, path := range paths {
		original, err := os.Lstat(filepath.Join(workDir, "artifacts", name))
		if err != nil || !original.Mode().IsRegular() {
			return false
		}
		cached, err := os.Lstat(path)
		if err != nil || !os.SameFile(original, cached) {
			return false
		}
	}
	return true
}

// Only act on a process that still matches the task. A numeric PID can be
// reused between sessions. Missing or inconclusive evidence is a refusal.
func ownsPersistedProcess(pt PersistedTask, savedAt time.Time) bool {
	return pt.PID > 0 && pt.PID != os.Getpid() && pt.BinaryPath != "" && !savedAt.IsZero() && processMatchesTask(pt, savedAt)
}

func sameFileAt(path, expected string) bool {
	got, e := os.Stat(path)
	if e != nil {
		return false
	}
	want, e := os.Stat(expected)
	return e == nil && os.SameFile(got, want)
}

// A suspended process cannot handle a graceful stop until it resumes.
// Stop it without running stale code and confirm exit before reusing the
// checkpoint and work directory. Refuse a second writer if exit is uncertain.
func retireArtifactProcess(ctx context.Context, pt PersistedTask, savedAt time.Time) error {
	pid := pt.PID
	if pid <= 0 || pid == os.Getpid() {
		return fmt.Errorf("invalid saved worker pid")
	}
	// Obtain the process handle before probing ownership to pin the target
	// on systems that support handles or pidfds.
	proc, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	defer proc.Release()
	if !ownsPersistedProcess(pt, savedAt) {
		return fmt.Errorf("cannot confirm identity of saved worker")
	}
	if err := proc.Kill(); err != nil && isProcessAliveFunc(pid) {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	poll := time.NewTicker(20 * time.Millisecond)
	defer poll.Stop()
	for isProcessAliveFunc(pid) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-poll.C:
		}
	}
	return nil
}
