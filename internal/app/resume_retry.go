package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/nklisch/peeragent/internal/jobs"
	"github.com/nklisch/peeragent/internal/result"
)

// How long a follower pauses before each new try of a resume that failed
// before any work began; its length is how many tries follow the first.
var resumeRetryPauses = []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute}

// unbegunResume reports a suspended turn's resume that failed before its agent
// did anything, so the same prompt can go to the same session again. A run
// that moved to another account or retried within its job may have left work or
// a different session behind, and a policy refusal would only repeat.
func unbegunResume(job jobs.Job, res result.Result) bool {
	meta := res.Metadata
	return job.ResumeOf != nil && job.Spec.Resume != "" && res.Status == result.StatusFailed && meta.BeforeWork &&
		meta.AgentSession == job.Spec.Resume && len(meta.Attempts) <= 1 && meta.CapacityRetries == 0 &&
		res.Failure != "policy_refusal"
}

// earlierTries counts the failed resumes before job that it retries: the jobs
// between it and the suspended turn.
func earlierTries(job jobs.Job) int {
	tries := 0
	for ref := job.ResumeOf; ref != nil && tries < len(resumeRetryPauses); tries++ {
		store := jobs.NewStore(ref.CWD)
		prior, err := store.Load(ref.ID)
		if err != nil {
			break
		}
		if end, err := store.DeriveTurnEnd(prior); err != nil || end == nil || end.Kind == jobs.TurnSuspended {
			break
		}
		ref = prior.ResumeOf
	}
	return tries
}

// retryResume continues past a resume that failed before any work began: it
// follows the job its session went on as, or after a pause sends the same
// prompt again as a new job, claimed on the failed job as a resume is claimed
// on a suspended turn, so any number of followers retry it once. An empty next
// means the tries are used up. Next may be the failed job itself, when another
// follower's claim is to be read again.
func (s *Service) retryResume(ctx context.Context, store jobs.Store, job jobs.Job, res result.Result, say func(string)) (next, cwd string, err error) {
	cont, err := store.FindContinuation(job, sessionRefs)
	if err != nil {
		return "", "", err
	}
	if cont.Claim != nil {
		next, err := s.followClaim(ctx, store, job, *cont.Claim, say)
		if err != nil {
			return "", "", err
		}
		if next == "" {
			return job.ID, job.CWD, nil // the abandoned claim was cleared
		}
		return next, cont.Claim.CWD, nil
	}
	if cont.ContinuedBy != nil {
		say(fmt.Sprintf("peeragent wait: job %s failed before its turn began, and its session went on as job %s; following that job", job.ID, cont.ContinuedBy.ID))
		return cont.ContinuedBy.ID, cont.ContinuedBy.CWD, nil
	}
	tries := earlierTries(job)
	if tries >= len(resumeRetryPauses) {
		say(fmt.Sprintf("peeragent wait: the resume failed %d times before its turn began; nothing of its work is lost. %s", tries+1, resumeByHand(job)))
		return "", "", nil
	}
	if _, err := os.Stat(job.CWD); err != nil {
		return "", "", fmt.Errorf("job %s's resume failed before its turn began, and its folder %s no longer exists: %w", job.ID, job.CWD, err)
	}
	prompt, err := store.ReadPrompt(job.ID)
	if err != nil {
		return "", "", fmt.Errorf("read the prompt of job %s to try its resume again: %w", job.ID, err)
	}
	pause := resumeRetryPauses[tries]
	say(fmt.Sprintf("peeragent wait: job %s failed before its turn began (%s); trying the resume again in %s (retry %d of %d)", job.ID, strings.TrimSpace(res.FailureReason), pause, tries+1, len(resumeRetryPauses)))
	select {
	case <-ctx.Done():
		return "", "", ctx.Err()
	case <-time.After(pause):
	}
	next, err = s.resumeTurn(ctx, store, job, job.Spec.Resume, job.CWD, false, prompt)
	if errors.Is(err, jobs.ErrClaimed) {
		return job.ID, job.CWD, nil
	}
	if err != nil {
		return "", "", err
	}
	say(fmt.Sprintf("peeragent wait: resumed job %s's session again as job %s", job.ID, next))
	return next, job.CWD, nil
}

func resumeByHand(job jobs.Job) string {
	return fmt.Sprintf("Resume it by hand with `peeragent --async --resume %s --prompt-file %q`", job.ID, job.PromptPath)
}

// AdviseUnbegunTurn adds to a failed resume's summary what to do about it,
// when it failed before any work began.
func AdviseUnbegunTurn(job jobs.Job, res *result.Result) {
	if res.Status != result.StatusFailed || !res.Metadata.BeforeWork || job.Spec.Resume == "" || res.Failure == "policy_refusal" {
		return
	}
	advice := resumeByHand(job)
	if unbegunResume(job, *res) && earlierTries(job) < len(resumeRetryPauses) {
		advice = fmt.Sprintf("`peeragent wait %s` tries it again; a follower already waiting on it does so by itself. %s", job.ID, strings.Replace(advice, "Resume", "Or resume", 1))
	}
	res.Summary = strings.TrimRight(strings.TrimSpace(res.Summary), ".") + ". The turn had not begun, so nothing of its work is lost. " + advice
}
