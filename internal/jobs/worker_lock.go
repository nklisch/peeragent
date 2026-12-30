package jobs

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
)

const workerLockName = "worker.lock"

// WorkerLockState reports what a non-blocking probe of worker.lock saw.
const (
	WorkerLockHeld    = "held"
	WorkerLockFree    = "free"
	WorkerLockAbsent  = "absent"
	WorkerLockUnknown = "unknown"
)

// WorkerLock is a kernel file lock held by the live worker process for its
// entire lifetime. Because the kernel releases it automatically on exit, kill,
// OOM or reboot, and every process sharing the filesystem sees it regardless
// of PID namespaces, holding it is cross-namespace proof that the worker lives.
type WorkerLock struct {
	file *os.File
}

// Close releases the kernel lock. The lock file itself stays in place so
// concurrent probes always lock the same inode.
func (l *WorkerLock) Close() error {
	if l == nil || l.file == nil {
		return nil
	}
	err := l.file.Close()
	l.file = nil
	return err
}

// AcquireWorkerLock opens and exclusively locks <jobDir>/worker.lock for the
// calling worker process. Returns ErrLockBusy if another live worker holds it.
func (s Store) AcquireWorkerLock(id string) (*WorkerLock, error) {
	dir, err := s.jobDir(id)
	if err != nil {
		return nil, err
	}
	path := filepath.Join(dir, workerLockName)
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	acquired, err := tryLockFile(file)
	if err != nil {
		_ = file.Close()
		return nil, err
	}
	if !acquired {
		_ = file.Close()
		return nil, ErrLockBusy
	}
	// Best-effort owner stamp for human diagnostics; the kernel lock itself is authoritative.
	_ = file.Truncate(0)
	_, _ = file.Seek(0, 0)
	_, _ = file.Write(selfLockOwnerBytes())
	return &WorkerLock{file: file}, nil
}

// ProbeWorkerLock checks whether a worker currently holds <dir>/worker.lock
// without creating the file.
func ProbeWorkerLock(dir string) string {
	if dir == "" {
		return WorkerLockUnknown
	}
	path := filepath.Join(dir, workerLockName)
	file, err := os.OpenFile(path, os.O_RDWR, 0o600)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return WorkerLockAbsent
		}
		return WorkerLockUnknown
	}
	defer file.Close()
	acquired, err := tryLockFile(file)
	if err != nil {
		return WorkerLockUnknown
	}
	if !acquired {
		return WorkerLockHeld
	}
	return WorkerLockFree
}
