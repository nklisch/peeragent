package jobs

import (
	"os"
	"syscall"
	"unsafe"
)

// tryLockShared takes a shared lock on byte zero without waiting
// (LOCKFILE_FAIL_IMMEDIATELY without LOCKFILE_EXCLUSIVE_LOCK).
func tryLockShared(file *os.File) (bool, error) {
	var overlapped syscall.Overlapped
	ok, _, err := lockFileEx.Call(file.Fd(), 1, 0, 1, 0, uintptr(unsafe.Pointer(&overlapped)))
	if ok != 0 {
		return true, nil
	}
	if err == syscall.Errno(33) { // ERROR_LOCK_VIOLATION
		return false, nil
	}
	return false, err
}
