package app

import (
	"errors"
	"fmt"

	"github.com/nklisch/peeragent/internal/input"
	"github.com/nklisch/peeragent/internal/jobs"
	"github.com/nklisch/peeragent/internal/result"
)

// resumeOptions reuses session discovery from the launch guard. Creation time
// orders turns; progress updates on an older turn must not make it the latest.
// A resume keeps the latest job's model, effort and access mode, each unless
// the launch named its own.
func resumeOptions(delegation input.Delegation, previous []jobs.Job) (input.Delegation, string, error) {
	if delegation.Resume == "" || !delegation.InheritEffort && !delegation.InheritModel && !delegation.InheritAccess {
		return delegation, "", nil
	}
	if len(previous) == 0 {
		// With no earlier job, an access mode left unnamed is a new job's default.
		delegation.InheritAccess = false
		if !delegation.InheritEffort && !delegation.InheritModel {
			return delegation, "", nil
		}
		// A model left to the earlier job has nothing to come from.
		if delegation.InheritModel {
			return delegation, "", errors.New(input.ResumeSessionNotFound + delegation.Resume + "; name the model to resume it with, with --model")
		}
		return delegation, "previous session job not found; omitted --effort uses the current default", nil
	}
	latest := previous[0]
	for _, job := range previous[1:] {
		if job.CreatedAt.After(latest.CreatedAt) || job.CreatedAt.Equal(latest.CreatedAt) && job.ID > latest.ID {
			latest = job
		}
	}
	if delegation.InheritEffort {
		delegation.Effort = latest.Spec.Effort
	}
	if delegation.InheritModel {
		delegation.Model = latest.Spec.Model
	}
	if delegation.InheritAccess {
		delegation.FullAccess = latest.Spec.FullAccess || latest.Spec.Access == "full-access"
		delegation.InheritAccess = false
	}
	model, effort, err := input.NormalizeModelAndEffort(delegation.Agent, delegation.Model, delegation.Effort)
	if err != nil {
		return delegation, "", fmt.Errorf("resolve resumed model and effort: %w", err)
	}
	delegation.Effort, delegation.Model = effort, model
	delegation.InheritEffort, delegation.InheritModel = false, false
	return delegation, "", nil
}

// movedFolderNote tells a resumed conversation that its working folder moved.
// A resumed session can keep its tools' working directory at the folder its
// last job ran in (Antigravity does, even though session/resume names the new
// one), and that folder is often a removed worktree; the note says where the
// conversation now works.
func movedFolderNote(delegation input.Delegation, previous []jobs.Job) string {
	if delegation.Resume == "" || len(previous) == 0 {
		return ""
	}
	latest := previous[0]
	for _, job := range previous[1:] {
		if job.CreatedAt.After(latest.CreatedAt) || job.CreatedAt.Equal(latest.CreatedAt) && job.ID > latest.ID {
			latest = job
		}
	}
	if latest.CWD == "" || sameJobDirectory(latest.CWD, delegation.CWD) {
		return ""
	}
	return fmt.Sprintf("Your working folder is now %s. This conversation last worked in %s, which may no longer exist: run every tool and shell command in %s, changing into it first.\n\n",
		delegation.CWD, latest.CWD, delegation.CWD)
}

// protectSession prevents lost/interleaved work from two agents writing the
// same session. A terminal job or a recorded process that has exited is harmless.
// --allow-concurrent-session is the explicit escape hatch.
func protectSession(delegation input.Delegation, launch func([]jobs.Job) (result.Result, error)) (result.Result, error) {
	if delegation.Resume == "" {
		return launch(nil)
	}
	if delegation.AllowConcurrentSession {
		matches, err := previousSessionJobs(delegation.Agent, delegation.Resume, delegation.CWD)
		if err != nil {
			return failedDelegationResult(delegation, err), err
		}
		return launch(matches)
	}
	var res result.Result
	conflict := false
	err := jobs.WithSessionLaunchLock(delegation.Agent, delegation.Resume, func() error {
		matches, err := previousSessionJobs(delegation.Agent, delegation.Resume, delegation.CWD)
		if err != nil {
			return err
		}
		job, found, err := jobs.LiveSessionJob(matches)
		if err != nil {
			return err
		}
		if found {
			conflict = true
			return fmt.Errorf("session %s already has running job %s in %q; wait with --wait %s --cwd %q or cancel with --cancel %s --cwd %q; override with --allow-concurrent-session", delegation.Resume, job.ID, job.CWD, job.ID, job.CWD, job.ID, job.CWD)
		}
		res, err = launch(matches)
		return err
	})
	if err != nil && res.Status == "" {
		err = fmt.Errorf("protect resumed session (override with --allow-concurrent-session): %w", err)
		res = failedDelegationResult(delegation, err)
		if conflict {
			res.Metadata.ExitCode = 2
		}
	}
	return res, err
}
