package app

import (
	"context"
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
	cmd := exec.Command(executable, "--start-resume", job.ID, job.CWD)
	cmd.Dir = job.CWD
	jobs.ApplyDetachAttrs(cmd)
	if output, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("start resume worker %s: %w: %s", job.ID, err, strings.TrimSpace(string(output)))
	}
	return nil
}

// StartResumeWorker runs in the short-lived parent. If its follower dies
// before PID publication, a recovering follower can start another parent.
// Serialize them here, where the lock survives the follower's exit.
func StartResumeWorker(id, cwd string) error {
	executable, err := os.Executable()
	if err != nil {
		return err
	}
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
			return (ProcessLauncher{}).launchDetached(executable, current)
		})
		return err == nil, err
	})
}
