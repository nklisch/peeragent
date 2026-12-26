package app

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"time"

	"github.com/nklisch/peeragent/internal/heavy"
	"github.com/nklisch/peeragent/internal/jobs"
	"github.com/nklisch/peeragent/internal/result"
)

// CancelJob ends the job named, wherever its turns have got to: it walks to
// the newest one, and ends that running or parked. A job whose newest turn has
// ended keeps its result, and the lookup warning says nothing was canceled.
func (s *Service) CancelJob(ctx context.Context, raw JobRequest) (result.Result, error) {
	req, err := s.normalizeJobRequest(ctx, raw)
	if err != nil {
		return result.Result{}, err
	}
	for {
		store, job, claim, err := newestTurn(ctx, jobs.JobRef{ID: req.JobID, CWD: req.CWD})
		at := req
		if job.ID != "" {
			at.CWD, at.JobID = job.CWD, job.ID
		}
		if errors.Is(err, fs.ErrNotExist) {
			res, err := s.cancelTurn(ctx, at) // its folder is gone: the kept result answers
			if err == nil && at.JobID != req.JobID {
				res.Metadata.LookupWarning = joinWarning(fmt.Sprintf("job %s goes on as job %s", req.JobID, at.JobID), res.Metadata.LookupWarning)
			}
			return res, err
		}
		if err != nil {
			return result.Result{}, err
		}
		var res result.Result
		canceled := false
		if jobs.IsTerminalStatus(job.Status) {
			res, canceled, err = s.cancelParkedTurn(ctx, at, store, job, claim)
			if errors.Is(err, errTurnMoved) {
				continue
			}
		}
		if err == nil && !canceled {
			ended := jobs.IsTerminalStatus(job.Status) && job.Status != jobs.StatusCancelled
			res, err = s.cancelTurn(ctx, at)
			if err == nil && !ended && res.Status != result.StatusCancelled {
				// It ended first; if it parked, or failed before it began and is tried again, the next look ends that.
				if now, err := store.Load(job.ID); err == nil && jobs.IsTerminalStatus(now.Status) {
					if _, open, err := openTurn(store, now); err == nil && open {
						continue
					}
				}
				ended = true
			}
			if ended {
				res.Metadata.LookupWarning = fmt.Sprintf("nothing was canceled: job %s had already ended", job.ID)
			}
		}
		if err == nil && job.ID != req.JobID {
			res.Metadata.LookupWarning = joinWarning(fmt.Sprintf("job %s goes on as job %s", req.JobID, job.ID), res.Metadata.LookupWarning)
		}
		return res, err
	}
}

func joinWarning(a, b string) string {
	if b == "" {
		return a
	}
	return a + "; " + b
}

// openTurn says an ended turn would still go on when followed: it parked, or
// it is a resume that never began and has tries left.
func openTurn(store jobs.Store, job jobs.Job) (*jobs.TurnEnd, bool, error) {
	end, err := store.DeriveTurnEnd(job)
	if err != nil || end == nil {
		return end, false, err
	}
	if end.Kind == jobs.TurnSuspended {
		return end, true, nil
	}
	stored, exists, err := readStoredResult(job.ResultPath)
	if err != nil || !exists {
		return end, false, err
	}
	return end, unbegunResume(job, stored) && earlierTries(job) < len(resumeRetryPauses), nil
}

// cancelParkedTurn ends a turn that would go on when followed: its end becomes
// canceled with the reason, and a spent resume claim keeps any follower, one of
// an older release included, from starting its next turn. Its report, record and
// session stay, so it can still be resumed by hand. closed is false for a turn
// that would not go on; errTurnMoved means it was resumed since it was reached.
func (s *Service) cancelParkedTurn(ctx context.Context, req JobRequest, store jobs.Store, job jobs.Job, reachedWith *jobs.ResumeClaim) (res result.Result, closed bool, err error) {
	if _, open, err := openTurn(store, job); err != nil || !open {
		return res, false, err
	}
	reason := cmp.Or(req.Reason, "canceled while parked")
	err = jobs.Patiently(ctx, func() error {
		return store.WithTerminalLock(job.ID, false, func() error {
			current, err := store.Load(job.ID)
			if err != nil {
				return err
			}
			claim, err := store.ReadResumeClaim(job.ID)
			if err != nil {
				return err
			}
			if !sameClaim(claim, reachedWith) {
				return errTurnMoved
			}
			end, open, err := openTurn(store, current)
			if err != nil {
				return err
			}
			if !open {
				return errTurnMoved // another cancel closed it
			}
			if claim == nil {
				claim = &jobs.ResumeClaim{Session: current.Session(), Turn: job.ID, CWD: current.CWD, ClaimedAt: time.Now().UTC()}
			}
			// A canceled, uncreated child no longer owns the claim. Even an
			// older follower clearing by job ID alone must leave it spent.
			claim.Job, claim.Claimer, claim.Failed = "", nil, reason
			if err := store.ReplaceResumeClaim(job.ID, *claim); err != nil {
				return err
			}
			canceled := *end
			canceled.Kind, canceled.Reason, canceled.SealedAt = jobs.TurnCanceled, reason, time.Now().UTC()
			current.TurnEnd, current.Status = &canceled, jobs.StatusCancelled
			// The result, its archived copy and the index say the same, or a
			// waiter would still read the parked turn's success.
			stored, exists, err := readStoredResult(current.ResultPath)
			if err != nil {
				return err
			}
			if exists {
				stored.Status, stored.TurnEnd = result.StatusCancelled, &canceled
				stored.Summary = parkedCanceled(job.ID, reason)
				if err := WriteJobResult(current.ResultPath, stored); err != nil {
					return err
				}
				publishSettled(current, &stored)
			}
			return store.Save(current)
		})
	})
	if err != nil {
		return res, false, err
	}
	_ = jobs.CloseContinuation(job.ID)
	if res, err = s.JobResult(ctx, req); err != nil {
		return res, false, err
	}
	left, known := heavy.Pending(0, job.Session(), cancelLiveJobsLimit)
	res.PendingHeavySteps = left
	if !known {
		res.Summary += "; heavy did not answer, so jobs it submitted may still run"
	} else if len(left) > 0 {
		res.Summary += fmt.Sprintf("; %d heavy job(s) it submitted still run", len(left))
	}
	return res, true, nil
}

func parkedCanceled(id, reason string) string {
	return fmt.Sprintf("Parked job %s canceled: %s. Its turn will not be resumed", id, reason)
}

// errWaitSetChanged is a parked turn that waits for something else than its follower read.
var errWaitSetChanged = errors.New("the turn's wait set changed")

func sealedWait(job jobs.Job) *jobs.WaitSet {
	if job.TurnEnd == nil {
		return nil
	}
	return job.TurnEnd.WaitSet
}

// sameWait says two wait sets are over at the same moment: the same mode, members and required ones. Without either sealed
// set there is nothing to compare.
func sameWait(a, b *jobs.WaitSet) bool {
	if a == nil || b == nil {
		return true
	}
	same := func(x, y jobs.WaitMember) bool {
		return x.Kind == y.Kind && x.Handle == y.Handle && x.Required == y.Required
	}
	return a.Mode == b.Mode && slices.EqualFunc(a.Members, b.Members, same)
}

// waitUntilClaimed ends the returned context when the parked turn is claimed
// or canceled while a follower waits on its heavy jobs, or parked on more than
// the set it waits for (`peeragent park --job`).
func waitUntilClaimed(ctx context.Context, store jobs.Store, id string, set *jobs.WaitSet) (context.Context, context.CancelCauseFunc) {
	waiting, stop := context.WithCancelCause(ctx)
	go func() {
		for {
			select {
			case <-waiting.Done():
				return
			case <-time.After(followInterval):
			}
			if claim, err := store.ReadResumeClaim(id); err == nil && claim != nil {
				stop(jobs.ErrClaimed)
				return
			}
			if job, err := store.Load(id); errors.Is(err, fs.ErrNotExist) || err == nil && !sameWait(set, sealedWait(job)) {
				stop(errWaitSetChanged)
				return
			}
		}
	}()
	return waiting, stop
}

func movedMeanwhile(ctx context.Context) bool {
	cause := context.Cause(ctx)
	return errors.Is(cause, jobs.ErrClaimed) || errors.Is(cause, errWaitSetChanged)
}
