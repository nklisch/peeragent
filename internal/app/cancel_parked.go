package app

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/nklisch/peeragent/internal/heavy"
	"github.com/nklisch/peeragent/internal/jobs"
	"github.com/nklisch/peeragent/internal/result"
)

// cancelParkedTurn ends a turn that parked and that nobody has resumed: its
// end becomes canceled with the reason, and a spent resume claim keeps any
// follower, one of an older release included, from starting its next turn. Its
// report, record and session stay, so it can still be resumed by hand. closed
// is false for a job that is not parked.
func (s *Service) cancelParkedTurn(ctx context.Context, req JobRequest, store jobs.Store, job jobs.Job) (res result.Result, closed bool, err error) {
	end, err := store.DeriveTurnEnd(job)
	if err != nil || end == nil || end.Kind != jobs.TurnSuspended {
		return res, false, err
	}
	reason := cmp.Or(req.Reason, "canceled while parked")
	var next jobs.JobRef
	err = jobs.Patiently(ctx, func() error {
		return store.WithTerminalLock(job.ID, false, func() error {
			current, err := store.Load(job.ID)
			if err != nil {
				return err
			}
			if end, err = store.DeriveTurnEnd(current); err != nil {
				return err
			}
			if end.Kind != jobs.TurnSuspended {
				return nil // another cancel closed it
			}
			cont, err := store.FindContinuation(current, sessionRefs)
			if err != nil {
				return err
			}
			if cont.ContinuedBy != nil {
				next = *cont.ContinuedBy
				return nil
			}
			claim := jobs.ResumeClaim{Session: current.Session(), Turn: job.ID, CWD: current.CWD, ClaimedAt: time.Now().UTC()}
			if cont.Claim != nil {
				if cont.Claim.Failed == "" {
					_, started, err := claimedJob(*cont.Claim)
					if err != nil {
						return err
					}
					if started || cont.Claim.Claimer != nil && !cont.Claim.Claimer.Gone() {
						next = jobs.JobRef{ID: cont.Claim.Job, CWD: cont.Claim.CWD}
						return nil
					}
				}
				claim = *cont.Claim
			}
			claim.Claimer, claim.Failed = nil, reason
			if err := store.ReplaceResumeClaim(job.ID, claim); err != nil {
				return err
			}
			canceled := *end
			canceled.Kind, canceled.Reason, canceled.SealedAt = jobs.TurnCanceled, reason, time.Now().UTC()
			end, current.TurnEnd = &canceled, &canceled
			current.Status = jobs.StatusCancelled
			// The result, its archived copy and the index say the same, or a
			// waiter would still read the parked turn's success.
			stored, exists, err := readStoredResult(current.ResultPath)
			if err != nil {
				return err
			}
			if exists {
				stored.Status, stored.TurnEnd = result.StatusCancelled, end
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
	if next.ID != "" {
		return res, false, runningAs(job.ID, next)
	}
	_ = jobs.CloseContinuation(job.ID)
	if res, err = s.JobResult(ctx, req); err != nil {
		return res, false, err
	}
	res.Status, res.TurnEnd = result.StatusCancelled, end
	res.Summary = parkedCanceled(job.ID, end.Reason)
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

// runningAs names the job a parked turn goes on as now.
func runningAs(id string, next jobs.JobRef) error {
	for range 1000 {
		store := jobs.NewStore(next.CWD)
		job, err := store.Load(next.ID)
		if err != nil {
			break
		}
		cont, err := store.FindContinuation(job, sessionRefs)
		if err != nil || cont.Claim == nil || cont.Claim.Failed != "" {
			if jobs.IsTerminalStatus(job.Status) {
				if end, err := store.DeriveTurnEnd(job); err == nil && end != nil && end.Kind != jobs.TurnSuspended {
					return fmt.Errorf("job %s was resumed and ended as job %s (%s): nothing to cancel", id, job.ID, end.Kind)
				}
			}
			break
		}
		next = jobs.JobRef{ID: cont.Claim.Job, CWD: cont.Claim.CWD}
	}
	return fmt.Errorf("job %s was already resumed and goes on as job %s; nothing was canceled: use `peeragent --cancel %s`", id, next.ID, next.ID)
}

// waitUntilClaimed ends the returned context when the parked turn is claimed
// or canceled while a follower waits on its heavy jobs.
func waitUntilClaimed(ctx context.Context, store jobs.Store, id string) (context.Context, context.CancelCauseFunc) {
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
		}
	}()
	return waiting, stop
}

func claimedMeanwhile(ctx context.Context) bool {
	return errors.Is(context.Cause(ctx), jobs.ErrClaimed)
}
