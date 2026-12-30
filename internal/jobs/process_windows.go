package jobs

import "syscall"

func ProcessExists(pid int) bool {
	if pid <= 1 {
		return false
	}
	exists, known, _ := processStatus(pid)
	return !known || exists
}

func processStatus(pid int) (exists bool, known bool, detail string) {
	if pid <= 1 {
		return false, false, "invalid_pid"
	}
	// SYNCHRONIZE permits a zero-time wait without terminating the process.
	handle, err := syscall.OpenProcess(syscall.SYNCHRONIZE, false, uint32(pid))
	if err == syscall.ERROR_ACCESS_DENIED {
		return true, true, "alive"
	}
	// ERROR_INVALID_PARAMETER (87) is returned by OpenProcess when the PID does not exist.
	if err == syscall.Errno(87) {
		return false, true, "not_found"
	}
	if err != nil {
		return false, false, err.Error()
	}
	defer syscall.CloseHandle(handle)
	status, err := syscall.WaitForSingleObject(handle, 0)
	if err != nil {
		return false, false, err.Error()
	}
	if status == uint32(syscall.WAIT_TIMEOUT) {
		return true, true, "alive"
	}
	if status == uint32(syscall.WAIT_OBJECT_0) {
		return false, true, "exited"
	}
	return false, false, "wait_unknown"
}
