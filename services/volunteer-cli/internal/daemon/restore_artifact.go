package daemon

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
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

// workerIdentity is what a saved native worker's PID refers to now.
type workerIdentity int

const (
	// workerGone: the saved worker has exited. No process has its PID, or
	// the process that has it now started at another time.
	workerGone workerIdentity = iota
	// workerVerified: the live process is the saved worker.
	workerVerified
	// workerUnverified: a live process holds the PID and may be the worker.
	// It is never signalled, and anything it may hold stays held.
	workerUnverified
)

// processStartFunc reads a live process's start token (processStartToken).
// Tests replace it.
var processStartFunc = processStartToken

// identifySavedWorker matches a saved PID against the process holding it now.
// A recorded start token decides exactly. Without one, a process that started
// well after the record was saved is not the worker; otherwise the saved
// binary, work directory and start window must match, and a mismatch is not
// proof that the worker exited, so it stays unverified.
func identifySavedWorker(pt PersistedTask, savedAt time.Time) workerIdentity {
	if pt.PID <= 0 || pt.PID == os.Getpid() || !isProcessAliveFunc(pt.PID) {
		return workerGone
	}
	if pt.PIDStart != "" {
		start, err := processStartFunc(pt.PID)
		switch {
		case err != nil && !isProcessAliveFunc(pt.PID):
			return workerGone
		case err != nil:
			return workerUnverified
		case start != pt.PIDStart:
			return workerGone
		}
		return workerVerified
	}
	if savedAt.IsZero() {
		return workerUnverified
	}
	// The worker was running when its record was saved. A process that
	// started later is another process that has taken the PID.
	if start, err := processStartTime(pt.PID); err == nil && start.After(savedAt.Add(recordClockTolerance)) {
		return workerGone
	}
	if pt.BinaryPath != "" && processMatchesTask(pt, savedAt) {
		return workerVerified
	}
	return workerUnverified
}

// recordClockTolerance is how much later than a record's save a process
// must have started before it is taken to be another process. Windows and
// macOS stamp a process's start with the clock of that moment, and Linux
// derives it from the boot time on the clock of now, so a clock set back
// between the worker's start and the save, or forward since the save, by
// up to this much cannot make the worker itself look new.
const recordClockTolerance = 10 * time.Minute

// statStartTicks returns field 22 of a Linux /proc/<pid>/stat line, the
// process's start time in clock ticks since boot. The command name in field
// 2 may itself contain spaces and parentheses, so count from its closing one.
func statStartTicks(stat []byte) (string, error) {
	end := bytes.LastIndexByte(stat, ')')
	if end < 0 {
		return "", errors.New("malformed process status")
	}
	fields := strings.Fields(string(stat[end+1:]))
	if len(fields) < 20 {
		return "", errors.New("short process status")
	}
	if _, err := strconv.ParseUint(fields[19], 10, 64); err != nil {
		return "", fmt.Errorf("process start time: %w", err)
	}
	return fields[19], nil
}

func sameFileAt(path, expected string) bool {
	got, e := os.Stat(path)
	if e != nil {
		return false
	}
	want, e := os.Stat(expected)
	return e == nil && os.SameFile(got, want)
}

var errUnverifiedWorker = errors.New("cannot confirm identity of saved worker")

// workerSignal is what savedProcess can ask of a worker.
type workerSignal int

const (
	signalSuspend workerSignal = iota
	signalResume
	signalStop // a request to stop, where the system has one
	signalKill
)

// stopProcessFunc, when a test sets it, receives every stop request and kill
// meant for a verified saved worker in place of the worker's handle.
var stopProcessFunc func(pid int) error

// savedProcess is a native worker that an earlier session started, opened
// once its saved record has identified it. Every later poll, suspend,
// resume and stop goes to it: on Windows the open handle keeps the PID from
// passing to another process, and on Linux it is a pidfd, which names one
// process for good. On macOS, and on a Linux kernel without pidfds, there is
// no such handle: the start time is checked again just before each signal,
// which leaves a moment between check and signal in which the PID could
// change hands.
type savedProcess struct {
	pid   int
	start string // start token when opened; "" if the system gave none
	os    workerOSHandle
}

// openSavedProcess opens the worker pt names. The handle is opened before
// the identity check, so the process checked is the process kept.
func openSavedProcess(pt PersistedTask, savedAt time.Time) (*savedProcess, error) {
	h, err := openWorkerOSHandle(pt.PID)
	if err != nil {
		return nil, err
	}
	if identifySavedWorker(pt, savedAt) != workerVerified {
		h.close()
		return nil, errUnverifiedWorker
	}
	start, err := h.start()
	if err != nil && pt.PIDStart != "" || err == nil && pt.PIDStart != "" && start != pt.PIDStart {
		h.close()
		return nil, errUnverifiedWorker
	}
	return &savedProcess{pid: pt.PID, start: start, os: h}, nil
}

// current reports whether the PID still names the opened process.
func (p *savedProcess) current() bool {
	if p.os.pinned() {
		return true
	}
	if p.start == "" {
		return p.os.alive()
	}
	start, err := processStartToken(p.pid)
	return err == nil && start == p.start
}

// Alive reports whether the worker is still running.
func (p *savedProcess) Alive() bool { return p.os.alive() && p.current() }

func (p *savedProcess) PID() int { return p.pid }

func (p *savedProcess) Suspend() error { return p.send(signalSuspend) }

func (p *savedProcess) Resume() error { return p.send(signalResume) }

func (p *savedProcess) send(s workerSignal) error {
	if (s == signalStop || s == signalKill) && stopProcessFunc != nil {
		return stopProcessFunc(p.pid)
	}
	if !p.current() {
		return errors.New("saved worker has exited")
	}
	return p.os.signal(s)
}

// savedWorkerExitWait bounds the wait for a killed worker's exit.
const savedWorkerExitWait = 2 * time.Second

// stop ends the worker and returns nil only once its exit has been seen.
// With grace > 0 it first asks the worker to stop and allows it that long to
// write a final checkpoint.
func (p *savedProcess) stop(ctx context.Context, grace time.Duration) error {
	if grace > 0 && p.send(signalStop) == nil && p.awaitExit(ctx, grace) {
		return nil
	}
	if err := p.send(signalKill); err != nil && p.Alive() {
		return err
	}
	if !p.awaitExit(ctx, savedWorkerExitWait) {
		return errors.New("saved worker did not exit")
	}
	return nil
}

func (p *savedProcess) awaitExit(ctx context.Context, limit time.Duration) bool {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	poll := time.NewTicker(20 * time.Millisecond)
	defer poll.Stop()
	for p.Alive() {
		select {
		case <-ctx.Done():
			return false
		case <-poll.C:
		}
	}
	return true
}

// Close releases the handle. The process itself is not affected.
func (p *savedProcess) Close() { p.os.close() }

// stopSavedWorker ends a native worker that is not a child of this process,
// such as one saved by an earlier session, and returns nil only once the
// worker is known to have exited. A process the record does not identify as
// the worker is never signalled.
func stopSavedWorker(ctx context.Context, pt PersistedTask, savedAt time.Time, grace time.Duration) error {
	if identifySavedWorker(pt, savedAt) == workerGone {
		return nil
	}
	proc, err := openSavedProcess(pt, savedAt)
	if err != nil {
		if identifySavedWorker(pt, savedAt) == workerGone {
			return nil
		}
		return err
	}
	defer proc.Close()
	return proc.stop(ctx, grace)
}

// A suspended process cannot handle a graceful stop until it resumes.
// Stop it without running stale code and confirm exit before reusing the
// checkpoint and work directory. Refuse a second writer if exit is uncertain.
func retireArtifactProcess(ctx context.Context, pt PersistedTask, savedAt time.Time) error {
	return stopSavedWorker(ctx, pt, savedAt, 0)
}
