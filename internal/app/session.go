package app

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/nklisch/peeragent/internal/input"
	"github.com/nklisch/peeragent/internal/jobs"
	"github.com/nklisch/peeragent/internal/result"
)

func latestSessionJob(previous []jobs.Job) (jobs.Job, bool) {
	if len(previous) == 0 {
		return jobs.Job{}, false
	}
	latest := previous[0]
	for _, job := range previous[1:] {
		if job.CreatedAt.After(latest.CreatedAt) || job.CreatedAt.Equal(latest.CreatedAt) && job.ID > latest.ID {
			latest = job
		}
	}
	return latest, true
}

// assignmentOf follows the saved assignment across session and account changes.
// Each turn stores the source directly so intermediate jobs can expire.
func assignmentOf(job jobs.Job) *jobs.JobRef {
	if job.Origin != nil {
		if ref, err := correctedAssignment(job); err != nil && !errors.Is(err, os.ErrNotExist) {
			fmt.Fprintf(os.Stderr, "peeragent: read assignment correction for %s: %v\n", job.ID, err)
		} else if ref != nil {
			return ref
		}
		return job.Origin
	}
	return &jobs.JobRef{ID: job.ID, CWD: job.CWD}
}

// A missing assignment leaves the pool on the session's own account.
// Never substitute another task if the source record has expired.
func readAssignment(job jobs.Job) (jobs.Job, string) {
	ref := assignmentOf(job)
	store := jobs.NewStore(ref.CWD)
	start := job
	if ref.ID != job.ID {
		var err error
		start, err = store.Load(ref.ID)
		if err != nil {
			return job, ""
		}
	}
	task, err := store.ReadPrompt(ref.ID)
	if err != nil {
		return job, ""
	}
	return start, strings.TrimSpace(task)
}

// resumeOptions reuses session discovery from the launch guard. Creation time
// orders turns; progress updates on an older turn must not make it the latest.
// A resume keeps the latest job's model and effort, each unless
// the launch named its own.
func resumeOptions(delegation input.Delegation, previous []jobs.Job) (input.Delegation, string, error) {
	if delegation.Resume == "" || !delegation.InheritEffort && !delegation.InheritModel {
		return delegation, "", nil
	}
	latest, ok := latestSessionJob(previous)
	if !ok {
		// A model left to the earlier job has nothing to come from.
		if delegation.InheritModel {
			return delegation, "", errors.New(input.ResumeSessionNotFound + delegation.Resume + "; name the model to resume it with, with --model")
		}
		return delegation, "previous session job not found; omitted --effort uses the current default", nil
	}
	if delegation.InheritEffort {
		delegation.Effort = latest.Spec.Effort
	}
	if delegation.InheritModel {
		delegation.Model = latest.Spec.Model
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
	if delegation.Resume == "" {
		return ""
	}
	latest, ok := latestSessionJob(previous)
	if !ok || latest.CWD == "" || sameJobDirectory(latest.CWD, delegation.CWD) {
		return ""
	}
	return fmt.Sprintf("Your working folder is now %s. This conversation last worked in %s, which may no longer exist: run every tool and shell command in %s, changing into it first.\n\n",
		delegation.CWD, latest.CWD, delegation.CWD)
}

// claimSuspendedTurn records a manual resume claim on the session's latest job
// when that turn ended suspended, before the new job folder exists. Lock order:
// the caller already holds the session launch lock (unless overridden), and
// this function takes only the suspended turn's job lock.
func claimSuspendedTurn(delegation *input.Delegation, previous []jobs.Job) (*jobs.ResumeClaim, jobs.Store, bool, error) {
	latest, ok := latestSessionJob(previous)
	if !ok || latest.IndexedOnly {
		return nil, jobs.Store{}, false, nil
	}
	turnStore := jobs.NewStore(latest.CWD)
	end, err := turnStore.DeriveTurnEnd(latest)
	if err != nil || end == nil || end.Kind != jobs.TurnSuspended {
		return nil, turnStore, false, err
	}
	var (
		claimed  *jobs.ResumeClaim
		conflict bool
	)
	err = turnStore.WithJobLock(latest.ID, func() error {
		// A cancel may have ended the turn since it was read.
		current, err := turnStore.Load(latest.ID)
		if err != nil {
			return err
		}
		if end, err := turnStore.DeriveTurnEnd(current); err != nil {
			return err
		} else if end == nil || end.Kind != jobs.TurnSuspended {
			return fmt.Errorf("job %s was canceled while this resume started; run it again to resume its session anyway", latest.ID)
		}
		existing, err := turnStore.ReadResumeClaim(latest.ID)
		if err != nil {
			return err
		}
		if existing != nil && existing.Failed == "" {
			if delegation.JobID != "" && existing.Job == delegation.JobID {
				return nil // This launch is the follower's own claimed resume.
			}
			if delegation.AllowConcurrentSession {
				return nil // Explicit concurrent override leaves the existing claim alone.
			}
			conflict = true
			return fmt.Errorf("nothing was started: another job in %q already goes on with that session's parked turn; %s", existing.CWD,
				otherwise(jobs.Job{ID: existing.Job, CWD: existing.CWD}, writeBeside))
		}
		if delegation.JobID == "" {
			id, err := jobs.NewJobID()
			if err != nil {
				return err
			}
			delegation.JobID = id
		}
		self := jobs.IdentifyProcess(os.Getpid())
		claim := jobs.ResumeClaim{
			Session:   delegation.Resume,
			Turn:      latest.ID,
			Job:       delegation.JobID,
			CWD:       delegation.CWD,
			Manual:    true,
			Claimer:   &self,
			ClaimedAt: time.Now().UTC(),
		}
		if existing != nil {
			// A resume by hand recovers a failed claim by replacing it.
			if err := turnStore.ReplaceResumeClaim(latest.ID, claim); err != nil {
				return err
			}
		} else {
			if err := turnStore.ClaimResume(latest.ID, claim); err != nil {
				return err
			}
		}
		claimed = &claim
		return nil
	})
	return claimed, turnStore, conflict, err
}

// The CLI's mailbox read can precede an entire competing turn. Recheck it
// under the session launch lock, then claimSuspendedTurn serializes the
// final decision with any competing cancel or automatic resume.
func checkUnreadResume(d *input.Delegation, previous []jobs.Job) error {
	store := jobs.NewStore(d.CWD)
	job, err := store.Load(d.UnreadJobID)
	if err != nil {
		return err
	}
	if job.Status == jobs.StatusCancelled || job.Session() != d.Resume {
		return fmt.Errorf("job %s was canceled or changed session; use --resume to start another turn explicitly", job.ID)
	}
	end, err := store.DeriveTurnEnd(job)
	if err != nil {
		return err
	}
	if end != nil && end.Kind == jobs.TurnSuspended {
		if latest, ok := latestSessionJob(previous); !ok || latest.ID != job.ID || latest.IndexedOnly {
			return fmt.Errorf("job %s is no longer the latest parked turn; follow it with peeragent wait %s", job.ID, job.ID)
		}
		if d.Returns == "" {
			d.Returns = job.Spec.Returns
		}
		d.FollowerUnit = job.FollowerUnit
		d.TaskText = "The sender resumed you early. Your previous wait ended without collecting its results. Running jobs continue. Read the messages below first, then register any waits you still need.\n\n" + d.TaskText
	}
	m, err := store.Mailbox(job.ID)
	if err != nil {
		return err
	}
	if m.UnreadCount() == 0 {
		return fmt.Errorf("job %s has no unread messages left", job.ID)
	}
	return nil
}

// otherwise says how to find the job that has the session, without its id, and
// what to do in its place.
func otherwise(job jobs.Job, also string) string {
	return fmt.Sprintf("its id ends in %s, `peeragent list --checkout %q` shows it. For a new conversation name --agent and --model in place of --resume; %s", job.ID[len(job.ID)-8:], job.CWD, also)
}

const writeBeside = "--allow-concurrent-session writes beside it all the same"

// parkedTurn is the session's last turn where that waits for jobs to end, or nil.
func parkedTurn(previous []jobs.Job) (*jobs.Job, error) {
	latest, ok := latestSessionJob(previous)
	if !ok || latest.IndexedOnly {
		return nil, nil
	}
	end, err := jobs.NewStore(latest.CWD).DeriveTurnEnd(latest)
	if err != nil || end == nil || end.Kind != jobs.TurnSuspended {
		return nil, err
	}
	return &latest, nil
}

// protectSession prevents lost/interleaved work from two agents writing the
// same session and gives a manual resume of a suspended turn its claim before
// the new job folder exists. --allow-concurrent-session bypasses the session
// lock and leaves any existing claim naming another job alone.
func protectSession(delegation input.Delegation, launch func(input.Delegation, []jobs.Job) (result.Result, error)) (result.Result, error) {
	if delegation.Resume == "" {
		return launch(delegation, nil)
	}
	var (
		res      result.Result
		conflict bool
	)
	run := func() error {
		matches, err := previousSessionJobs(delegation.Agent, delegation.Resume, delegation.CWD)
		if err != nil {
			return err
		}
		if !delegation.AllowConcurrentSession {
			job, found, err := jobs.LiveSessionJob(matches)
			if err != nil {
				return err
			}
			if found {
				conflict = true
				return fmt.Errorf("nothing was started: that session is busy with another job, in %q since %s; %s", job.CWD, job.CreatedAt.UTC().Format("15:04 UTC"), otherwise(job, writeBeside))
			}
		}
		if delegation.IfIdle {
			parked, err := parkedTurn(matches)
			if err != nil {
				return err
			}
			if parked != nil {
				conflict = true
				return fmt.Errorf("nothing was started: that session is parked in %q and goes on by itself once its jobs end; %s", parked.CWD, otherwise(*parked, "without --if-idle this launch takes the parked turn over"))
			}
		}
		if delegation.UnreadJobID != "" {
			if err := checkUnreadResume(&delegation, matches); err != nil {
				conflict = true
				return err
			}
		}
		claimed, turnStore, claimConflict, err := claimSuspendedTurn(&delegation, matches)
		if err != nil {
			conflict = claimConflict
			return err
		}
		res, err = launch(delegation, matches)
		if claimed != nil {
			if err != nil {
				releaseErr := turnStore.WithJobLockBlocking(claimed.Turn, func() error {
					return releaseResumeClaim(turnStore, *claimed, err)
				})
				return errors.Join(err, releaseErr)
			}
			_ = jobs.CloseContinuation(claimed.Turn)
		}
		return err
	}
	var err error
	if delegation.AllowConcurrentSession {
		err = run()
	} else {
		err = jobs.WithSessionLaunchLock(delegation.Agent, delegation.Resume, run)
	}
	if err != nil && res.Status == "" {
		if !delegation.AllowConcurrentSession {
			err = fmt.Errorf("protect resumed session: %w", err)
		}
		res = refusedLaunch(delegation, err)
		if conflict {
			res.Metadata.ExitCode = 2
		}
	}
	return res, err
}
