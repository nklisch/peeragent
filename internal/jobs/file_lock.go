package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strconv"
	"strings"
	"time"
)

// lockBusyError is a lock another live process kept for the whole wait.
// It names the last holder seen and how long that one had held the lock.
type lockBusyError struct {
	path   string
	waited time.Duration
	holder lockOwner
	held   time.Duration
}

func (e lockBusyError) Error() string {
	text := fmt.Sprintf("acquire job lock %s: timed out after %s", e.path, e.waited.Round(time.Second))
	if e.holder.PID == 0 {
		return text
	}
	who := fmt.Sprintf("pid %d", e.holder.PID)
	if e.holder.Doing != "" {
		who += " (" + e.holder.Doing + ")"
	}
	return fmt.Sprintf("%s; held by %s for %s, still running", text, who, e.held.Round(100*time.Millisecond))
}

func (lockBusyError) Is(target error) bool { return target == ErrLockBusy }

// lockOwner is what a holder writes in its lock file.
type lockOwner struct {
	ProcessIdentity
	Doing string `json:"doing,omitempty"`
}

// readLockOwner reads who holds the lock and for how long. A missing, empty
// or unreadable owner file is a zero owner.
func readLockOwner(lockPath string) (owner lockOwner, held time.Duration) {
	data, err := os.ReadFile(lockPath)
	if err != nil {
		return
	}
	if json.Unmarshal(data, &owner) != nil {
		owner = lockOwner{}
		owner.PID, _ = strconv.Atoi(strings.TrimSpace(string(data)))
	}
	if info, err := os.Stat(lockPath); err == nil {
		held = max(0, time.Since(info.ModTime()))
	}
	return
}

// describeProcess says what a peeragent process is doing from its arguments,
// without repeating a prompt: the job it runs, or its subcommand.
func describeProcess(args []string) string {
	for i, arg := range args {
		if arg == "--job-run" && i+1 < len(args) && ValidateID(args[i+1]) == nil {
			return "job " + args[i+1]
		}
	}
	if len(args) > 2 && strings.HasSuffix(args[1], "-pool") && !strings.ContainsAny(args[1]+args[2], " \n") {
		return args[1] + " " + args[2]
	}
	return ""
}

// WithFileLock runs fn holding the lock at lockPath, as job locks are held.
func WithFileLock(lockPath string, fn func() error) error { return withFileLock(lockPath, fn) }

// WithFileLockPatient is WithFileLock that waits up to wait for another live
// process. Past the usual wait it also stops when ctx ends.
func WithFileLockPatient(ctx context.Context, lockPath string, wait time.Duration, fn func() error) error {
	return lockFile(ctx, lockPath, max(wait, jobLockTimeout), fn)
}

// TryWithFileLock returns ErrLockBusy immediately while another caller
// holds the lock. A background service can stand by without blocking shutdown.
func TryWithFileLock(lockPath string, fn func() error) error {
	return withFileLockWait(lockPath, 0, fn)
}

// ReadWithoutLock runs read without taking the lock at lockPath and reports
// whether no compatible writer held it meanwhile (see writeRevision). On false,
// read may have mixed two writes: discard what it read and take the lock.
func ReadWithoutLock(lockPath string, read func() error) bool {
	before, err := readRevision(lockPath)
	if err != nil || before.Owner != "" || before.Revision == "" || read() != nil {
		return false
	}
	after, err := readRevision(lockPath)
	return err == nil && after == before
}

// emptyLockStale is how long a lock file may stay empty, while this process
// holds the guard, before it counts as left by a holder that died.
const emptyLockStale = time.Second

func withFileLock(lockPath string, fn func() error) error {
	return withFileLockWait(lockPath, jobLockTimeout, fn)
}

// withFileLockWait is withFileLock with its own wait: incidental maintenance
// passes zero, a nonblocking attempt that rotates past a busy entry.
func withFileLockWait(lockPath string, wait time.Duration, fn func() error) error {
	return lockFile(context.Background(), lockPath, wait, fn)
}

func lockFile(ctx context.Context, lockPath string, wait time.Duration, fn func() error) error {
	// The guard inode stays in place: unlinking a kernel-locked inode would
	// let a second opener lock a different inode and enter the same critical section.
	guard, err := os.OpenFile(lockPath+".guard", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer guard.Close()
	started := time.Now()
	// expired ends the wait. A lock this process itself holds gets only the
	// usual wait: waiting longer could wait on this very call.
	expired := func() (bool, error) {
		waited := time.Since(started)
		if waited < min(wait, jobLockTimeout) {
			return false, nil
		}
		owner, held := readLockOwner(lockPath)
		if wait > 0 && owner.PID == os.Getpid() {
			return true, fmt.Errorf("acquire job lock %s: timed out after %s; this process holds it", lockPath, waited.Round(time.Second))
		}
		if waited < wait && ctx.Err() == nil {
			return false, nil
		}
		return true, lockBusyError{path: lockPath, waited: waited, holder: owner, held: held}
	}
	for {
		acquired, err := tryLockFile(guard)
		if err != nil {
			return err
		}
		if acquired {
			break
		}
		// Only a live process holds a kernel lock.
		if done, err := expired(); done {
			return err
		}
		time.Sleep(10 * time.Millisecond)
	}
	var emptySince time.Time
	for {
		file, err := os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			if _, err := file.Write(selfLockOwnerBytes()); err != nil {
				_ = file.Close()
				_ = os.Remove(lockPath)
				return err
			}
			if err := file.Close(); err != nil {
				_ = os.Remove(lockPath)
				return err
			}
			defer os.Remove(lockPath)
			if err := writeRevision(guard); err != nil {
				return err
			}
			return fn()
		}
		if !lockBusy(err) {
			return err
		}
		// Only a proven dead owner is recoverable. The kernel guard serializes
		// stale-file removal so two recoverers cannot unlink a new holder.
		data, readErr := os.ReadFile(lockPath)
		if errors.Is(readErr, fs.ErrNotExist) {
			continue
		}
		if readErr != nil {
			return readErr
		}
		var owner ProcessIdentity
		if json.Unmarshal(data, &owner) != nil {
			owner.PID, _ = strconv.Atoi(strings.TrimSpace(string(data)))
		}
		// A holder writes its identity right after creating the file; one that
		// stays empty was left by a holder that died in between.
		stale := owner.Gone()
		if len(data) == 0 {
			if emptySince.IsZero() {
				emptySince = time.Now()
			}
			stale = time.Since(emptySince) > emptyLockStale
		}
		if stale {
			if err := os.Remove(lockPath); err != nil && !os.IsNotExist(err) {
				return err
			}
			continue
		}
		if done, err := expired(); done {
			if owner.PID <= 1 {
				return fmt.Errorf("acquire job lock %s: timed out after %s (holder pid %d); remove the stale lock file manually if its identity cannot be checked", lockPath, time.Since(started).Round(time.Second), owner.PID)
			}
			return err
		}
		time.Sleep(10 * time.Millisecond)
	}
}
