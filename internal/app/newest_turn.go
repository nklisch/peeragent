package app

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"time"

	"github.com/nklisch/peeragent/internal/jobs"
)

// Every resume of a parked turn is a job with an id of its own, and a caller
// holds the first. newestTurn walks the resume claims from there.

// turnsMost bounds the walk against records that name each other.
const turnsMost = 10000

// claimPendingError is a turn whose resume is claimed by a living follower
// that has not created the job yet.
type claimPendingError struct{ turn, job string }

func (e *claimPendingError) Error() string {
	return fmt.Sprintf("job %s is being resumed as job %s, which does not exist yet; try again with either id", e.turn, e.job)
}

// newestTurn is the last turn of the chain ref begins, and the claim it was
// read with: nil or spent, or live when pending names a job still to come.
func newestTurn(ctx context.Context, ref jobs.JobRef) (store jobs.Store, job jobs.Job, claim *jobs.ResumeClaim, err error) {
	for range turnsMost {
		store = jobs.NewStore(ref.CWD)
		if job, err = store.Load(ref.ID); err != nil {
			job.ID, job.CWD = ref.ID, ref.CWD // Whose record it was that could not be read.
			return store, job, nil, err
		}
		var next *jobs.JobRef
		next, claim, err = goesOnAs(ctx, store, job)
		if err != nil || next == nil {
			return store, job, claim, err
		}
		ref = *next
	}
	return store, job, nil, fmt.Errorf("job %s's resumes do not end", ref.ID)
}

// goesOnAs is the job a turn goes on as, nil when it does not. A resume
// claimed but not created yet is waited for while its claimer lives.
func goesOnAs(ctx context.Context, store jobs.Store, job jobs.Job) (*jobs.JobRef, *jobs.ResumeClaim, error) {
	if !jobs.IsTerminalStatus(job.Status) {
		return nil, nil, nil
	}
	deadline := time.Now().Add(claimerPatience)
	for {
		claim, err := store.ReadResumeClaim(job.ID)
		if err != nil {
			return nil, nil, err
		}
		if claim == nil {
			end, err := store.DeriveTurnEnd(job)
			if err != nil || end == nil || end.Kind != jobs.TurnSuspended {
				return nil, nil, err
			}
			cont, err := store.FindContinuation(job, sessionRefs)
			return cont.ContinuedBy, nil, err
		}
		created, err := claimLives(*claim)
		if err != nil {
			return nil, nil, err
		}
		switch created {
		case claimCreated:
			return &jobs.JobRef{ID: claim.Job, CWD: claim.CWD}, claim, nil
		case claimSpent:
			return nil, claim, nil
		}
		if time.Now().After(deadline) {
			return nil, claim, &claimPendingError{job.ID, claim.Job}
		}
		select {
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		case <-time.After(claimerPollEvery):
		}
	}
}

type claimState int

const (
	claimSpent   claimState = iota // failed, or its claimer died before creating the job
	claimPending                   // its claimer lives and has not created the job
	claimCreated                   // the job exists, or existed and left its result
)

func claimLives(claim jobs.ResumeClaim) (claimState, error) {
	if claim.Failed != "" {
		return claimSpent, nil
	}
	_, err := jobs.NewStore(claim.CWD).Load(claim.Job)
	if err == nil {
		return claimCreated, nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return claimSpent, fmt.Errorf("load resume %s: %w", claim.Job, err)
	}
	if kept, err := jobs.ReadArchivedResult(claim.Job); err == nil && kept != nil {
		return claimCreated, nil
	}
	if claim.Claimer != nil && !claim.Claimer.Gone() {
		return claimPending, nil
	}
	return claimSpent, nil
}

// sameClaim says a turn's claim is still the one it was reached with.
func sameClaim(a, b *jobs.ResumeClaim) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Job == b.Job && a.Failed == b.Failed
}
