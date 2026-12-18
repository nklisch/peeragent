//go:build unix

package jobs

import (
	"os"
	"syscall"
)

// tryLockShared takes a shared kernel lock without waiting; any number of
// shared holders exclude only an exclusive one.
func tryLockShared(file *os.File) (bool, error) {
	err := syscall.Flock(int(file.Fd()), syscall.LOCK_SH|syscall.LOCK_NB)
	if err == syscall.EWOULDBLOCK || err == syscall.EAGAIN {
		return false, nil
	}
	return err == nil, err
}
