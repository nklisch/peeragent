package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/nklisch/peeragent/internal/jobs"
)

// Releasing a process handle and starting a new session still leave the
// worker in the follower's process tree. Give it a short-lived parent, like
// an async launch from the CLI. Only wait for that parent to publish the PID.
func launchResumeWorker(executable string, job jobs.Job) error {
	cmd := exec.Command(executable, "--start-resume", job.ID, job.CWD, job.Attempt)
	cmd.Dir = job.CWD
	jobs.ApplyDetachAttrs(cmd)
	output, err := cmd.CombinedOutput()
	if err == nil {
		return nil
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == LockBusyExit {
		err = jobs.ErrLockBusy // Its follower tries again; any other end is a refusal.
	}
	return fmt.Errorf("start resume worker %s: %w: %s", job.ID, err, strings.TrimSpace(string(output)))
}

// LockBusyExit is how the short-lived parent says that a lock was held for longer than it waits: a plain failure
// would leave a parked job asleep.
const LockBusyExit = 75

// StartResumeWorker runs in the short-lived parent. If its follower dies
// before PID publication, a recovering follower can start another parent.
// Serialize them here, where the lock survives the follower's exit.
func StartResumeWorker(id, cwd string, attempt ...string) error {
	delegated := ""
	if len(attempt) > 0 {
		delegated = attempt[0]
	}
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	return startResumeWorker(id, cwd, delegated, func(job jobs.Job) error {
		return (ProcessLauncher{}).launchDetached(executable, job)
	})
}

func startResumeWorker(id, cwd, delegated string, spawn func(jobs.Job) error) error {
	store := jobs.NewStore(cwd)
	job, err := store.Load(id)
	if err != nil {
		return err
	}
	lock := filepath.Join(filepath.Dir(job.LogPath), "resume-start.lock")
	return retryResumeStart(context.Background(), func() (bool, error) {
		err := jobs.WithFileLock(lock, func() error {
			current, err := store.Load(id)
			if err != nil {
				return err
			}
			if current.ResumeOf == nil {
				return fmt.Errorf("job %s has no turn to resume", id)
			}
			if current.Worker != nil || jobs.IsTerminalStatus(current.Status) {
				return nil
			}
			// Reserve a fresh attempt: the starter's own delegated attempt,
			// or one whose starter is gone. A live other starter keeps it.
			errLive := errors.New("live starter")
			reserved, err := store.ReserveAttempt(id, func(job jobs.Job) error {
				if job.Worker != nil || jobs.IsTerminalStatus(job.Status) || store.StartOf(job) == jobs.StartRegistered {
					return errLive
				}
				if delegated != "" && job.Attempt == delegated {
					return nil
				}
				if job.Starter != nil && !job.Starter.Gone() {
					return errLive
				}
				return nil
			})
			if errors.Is(err, errLive) {
				return nil
			}
			if err != nil {
				return err
			}
			// A retry after a failed spawn owns this reservation. Another
			// starter still needs its own delegation or proof we are gone.
			delegated = reserved.Attempt
			return spawn(reserved)
		})
		return err == nil, err
	})
}
