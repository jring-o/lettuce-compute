package daemon

import (
	"errors"
	"syscall"

	"golang.org/x/sys/unix"
)

// workerOSHandle is a pidfd: it names one process for good, so a signal
// sent through it cannot reach a later process given the same PID. On a
// kernel without pidfds it falls back to the PID, whose start time
// savedProcess checks again just before each use.
type workerOSHandle struct {
	pid, fd int
}

func openWorkerOSHandle(pid int) (workerOSHandle, error) {
	fd, err := unix.PidfdOpen(pid, 0)
	if errors.Is(err, unix.ENOSYS) {
		return workerOSHandle{pid: pid, fd: -1}, nil
	}
	if err != nil {
		return workerOSHandle{}, err
	}
	return workerOSHandle{pid: pid, fd: fd}, nil
}

func (w workerOSHandle) pinned() bool { return w.fd >= 0 }

func (w workerOSHandle) start() (string, error) { return processStartToken(w.pid) }

// alive reports a pidfd as readable once its process has exited, whether
// or not it has been reaped yet.
func (w workerOSHandle) alive() bool {
	if w.fd < 0 {
		return isProcessAlive(w.pid)
	}
	fds := []unix.PollFd{{Fd: int32(w.fd), Events: unix.POLLIN}}
	n, err := unix.Poll(fds, 0)
	return err != nil || n == 0
}

func (w workerOSHandle) signal(s workerSignal) error {
	sig := map[workerSignal]syscall.Signal{
		signalSuspend: syscall.SIGSTOP, signalResume: syscall.SIGCONT,
		signalStop: syscall.SIGTERM, signalKill: syscall.SIGKILL,
	}[s]
	if w.fd < 0 {
		return syscall.Kill(w.pid, sig)
	}
	return unix.PidfdSendSignal(w.fd, sig, nil, 0)
}

func (w workerOSHandle) close() {
	if w.fd >= 0 {
		unix.Close(w.fd)
	}
}
