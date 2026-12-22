//go:build !windows && !linux

package daemon

import (
	"errors"
	"syscall"
)

// workerOSHandle has no handle to hold on this platform: it signals by PID,
// and savedProcess checks the start time again before each use.
type workerOSHandle struct{ pid int }

func openWorkerOSHandle(pid int) (workerOSHandle, error) {
	if !isProcessAlive(pid) {
		return workerOSHandle{}, errors.New("no such process")
	}
	return workerOSHandle{pid: pid}, nil
}

func (w workerOSHandle) pinned() bool { return false }

func (w workerOSHandle) start() (string, error) { return processStartToken(w.pid) }

func (w workerOSHandle) alive() bool { return isProcessAlive(w.pid) }

func (w workerOSHandle) signal(s workerSignal) error {
	sig := map[workerSignal]syscall.Signal{
		signalSuspend: syscall.SIGSTOP, signalResume: syscall.SIGCONT,
		signalStop: syscall.SIGTERM, signalKill: syscall.SIGKILL,
	}[s]
	return syscall.Kill(w.pid, sig)
}

func (w workerOSHandle) close() {}
