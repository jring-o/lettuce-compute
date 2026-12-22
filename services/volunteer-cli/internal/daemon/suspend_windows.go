//go:build windows

package daemon

import (
	"fmt"

	"golang.org/x/sys/windows"
)

// nativeProcessHandle suspends/resumes a native process via NtSuspendProcess/NtResumeProcess.
type nativeProcessHandle struct {
	pid int
}

var (
	ntdll            = windows.NewLazySystemDLL("ntdll.dll")
	ntSuspendProcess = ntdll.NewProc("NtSuspendProcess")
	ntResumeProcess  = ntdll.NewProc("NtResumeProcess")
)

// NewNativeProcessHandle returns a handle for pid.
func NewNativeProcessHandle(pid int) ProcessHandle {
	return &nativeProcessHandle{pid: pid}
}

func (h *nativeProcessHandle) Suspend() error {
	return ntProcessCall(ntSuspendProcess, h.pid)
}

func (h *nativeProcessHandle) Resume() error {
	return ntProcessCall(ntResumeProcess, h.pid)
}

func (h *nativeProcessHandle) PID() int {
	return h.pid
}

// isProcessAlive checks whether a process with the given PID is still
// running. An exited process stays openable for as long as any handle to it
// is open, including this daemon's own while it waits for that exit, so ask
// whether the process object is signalled rather than whether it exists.
func isProcessAlive(pid int) bool {
	if pid <= 0 || uint64(pid) > uint64(^uint32(0)) {
		return false
	}
	handle, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.SYNCHRONIZE, false, uint32(pid))
	if err != nil {
		return false
	}
	defer windows.CloseHandle(handle)
	event, err := windows.WaitForSingleObject(handle, 0)
	return err == nil && event == uint32(windows.WAIT_TIMEOUT)
}

func ntProcessCall(proc *windows.LazyProc, pid int) error {
	handle, err := windows.OpenProcess(windows.PROCESS_SUSPEND_RESUME, false, uint32(pid))
	if err != nil {
		return fmt.Errorf("OpenProcess(%d): %w", pid, err)
	}
	defer windows.CloseHandle(handle)

	// windows.Handle is itself a uintptr alias, so pass it directly to LazyProc.Call.
	// Wrapping via unsafe.Pointer (uintptr -> unsafe.Pointer) violates the unsafe.Pointer
	// conversion rules and trips `go vet` (possible misuse of unsafe.Pointer).
	ret, _, _ := proc.Call(uintptr(handle))
	if ret != 0 {
		return fmt.Errorf("%s failed for PID %d: NTSTATUS 0x%x", proc.Name, pid, ret)
	}
	return nil
}
