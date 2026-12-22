package daemon

import (
	"fmt"
	"strconv"

	"golang.org/x/sys/windows"
)

// workerOSHandle is an open process handle. Windows does not give the PID
// to another process while it is open, and every call below acts on the
// process the handle was opened for, even after it has exited.
type workerOSHandle struct{ h windows.Handle }

func openWorkerOSHandle(pid int) (workerOSHandle, error) {
	if pid <= 0 || uint64(pid) > uint64(^uint32(0)) {
		return workerOSHandle{}, fmt.Errorf("invalid pid %d", pid)
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.SYNCHRONIZE|
		windows.PROCESS_SUSPEND_RESUME|windows.PROCESS_TERMINATE, false, uint32(pid))
	if err != nil {
		return workerOSHandle{}, err
	}
	return workerOSHandle{h}, nil
}

func (w workerOSHandle) pinned() bool { return true }

func (w workerOSHandle) start() (string, error) {
	created, err := handleCreated(w.h)
	if err != nil {
		return "", err
	}
	return strconv.FormatInt(created, 10), nil
}

func (w workerOSHandle) alive() bool {
	event, err := windows.WaitForSingleObject(w.h, 0)
	return err == nil && event == uint32(windows.WAIT_TIMEOUT)
}

func (w workerOSHandle) signal(s workerSignal) error {
	switch s {
	case signalSuspend, signalResume:
		call := ntSuspendProcess
		if s == signalResume {
			call = ntResumeProcess
		}
		if ret, _, _ := call.Call(uintptr(w.h)); ret != 0 {
			return fmt.Errorf("%s failed: NTSTATUS 0x%x", call.Name, ret)
		}
		return nil
	default: // no stop request a native process can trap
		return windows.TerminateProcess(w.h, 1)
	}
}

func (w workerOSHandle) close() { windows.CloseHandle(w.h) }
