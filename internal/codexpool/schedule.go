package codexpool

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"slices"
	"time"

	"github.com/nklisch/peeragent/internal/accountpool"
	"github.com/nklisch/peeragent/internal/jobs"
)

// ScheduleReset also authorizes the normal at-limit claim. Cancelling only
// the time leaves that mark intact. Removing the mark cancels both.
func (s Store) ScheduleReset(name, id string, enabled bool, at time.Time) error {
	if id == "" {
		return errors.New("choose a reset credit")
	}
	return s.withResets(func() error {
		now := s.now()
		return s.Update(now, func(cfg *Config, st *State) ([]Event, error) {
			for i := range cfg.Accounts {
				a := &cfg.Accounts[i]
				if a.Name != name {
					continue
				}
				if !enabled {
					delete(a.ScheduledResets, id)
					return nil, nil
				}
				for _, credit := range st.Account(name).AvailableCredits(now) {
					if credit.ID != id {
						continue
					}
					if credit.ExpiresAt.IsZero() {
						return nil, errors.New("credit has no known expiry")
					}
					if at.IsZero() {
						at = credit.ExpiresAt.Add(-15 * time.Minute)
						if at.Before(now) {
							at = now
						}
					} else if !at.After(now) || !at.Before(credit.ExpiresAt) {
						return nil, errors.New("choose a future time before expiry")
					}
					if a.PlannedResets == nil {
						a.PlannedResets = map[string]bool{}
					}
					if a.ScheduledResets == nil {
						a.ScheduledResets = map[string]accountpool.ResetSchedule{}
					}
					a.PlannedResets[id] = true
					a.ScheduledResets[id] = accountpool.ResetSchedule{At: at.UTC(), ExpiresAt: credit.ExpiresAt.UTC()}
					return nil, nil
				}
				return nil, errors.New("reset credit unavailable or expired")
			}
			return nil, errors.New("account not found")
		})
	})
}

// StartResetSchedule runs one scheduler per pool. Either service can take
// over the schedule lock when the other exits. Redemption and consent
// changes still use the separate reset lock.
func (s Store) StartResetSchedule(ctx context.Context, logger func(string, ...any)) func() {
	ctx, cancel := context.WithCancel(ctx)
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		s.runResetSchedule(ctx, logger)
	}()
	return func() { cancel(); <-stopped }
}

func (s Store) runResetSchedule(ctx context.Context, logger func(string, ...any)) {
	if logger == nil {
		logger = log.Printf
	}
	for ctx.Err() == nil {
		err := jobs.TryWithFileLock(s.base().Path("schedule.lock"), func() error {
			return s.watchResetSchedule(ctx)
		})
		// A missing pool has nothing scheduled. Try again if it appears.
		if err != nil && ctx.Err() == nil && !errors.Is(err, jobs.ErrLockBusy) && !os.IsNotExist(err) {
			logger("could not check scheduled Codex resets")
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(scheduleCheckInterval):
		}
	}
}

const scheduleCheckInterval = 2 * time.Second

// Configuration changes replace pool.json atomically. Check only its
// identity between deadlines, without locking the pool or opening SQLite.
func (s Store) watchResetSchedule(ctx context.Context) error {
	path := s.base().Path("pool.json")
	started := s.now()
	var previous os.FileInfo
	var next time.Time
	for ctx.Err() == nil {
		info, err := os.Stat(path)
		if err != nil {
			return err
		}
		if previous == nil || !os.SameFile(previous, info) || !previous.ModTime().Equal(info.ModTime()) ||
			(!next.IsZero() && !s.now().Before(next)) {
			next, err = s.runDueResets(ctx, started)
			if err != nil {
				return err
			}
			previous = info
		}
		delay := scheduleCheckInterval
		if !next.IsZero() {
			delay = min(delay, next.Sub(s.now()))
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
	}
	return ctx.Err()
}

func resetDueAt(plan accountpool.ResetSchedule) time.Time {
	when := plan.RetryAt
	if when.After(plan.ExpiresAt) {
		when = plan.ExpiresAt
	}
	if when.Before(plan.At) {
		when = plan.At
	}
	return when
}

// RunDueResets runs independently of browser polling and routing eligibility.
// The exact credit ID is the only authority to spend, even during a read outage.
func (s Store) RunDueResets(ctx context.Context, started time.Time) error {
	_, err := s.runDueResets(ctx, started)
	return err
}

func (s Store) runDueResets(ctx context.Context, started time.Time) (time.Time, error) {
	var next time.Time
	cfg, _, err := s.Load()
	if err != nil {
		return next, err
	}
	type pending struct {
		name, id string
		expiry   time.Time
	}
	var work []pending
	now := s.now()
	for _, a := range cfg.Accounts {
		for id, plan := range a.ScheduledResets {
			at := resetDueAt(plan)
			if !now.Before(at) {
				work = append(work, pending{a.Name, id, plan.ExpiresAt})
			} else if next.IsZero() || at.Before(next) {
				next = at
			}
		}
	}
	slices.SortFunc(work, func(a, b pending) int { return a.expiry.Compare(b.expiry) })
	var errs []error
	for _, w := range work {
		if ctx.Err() != nil {
			return next, ctx.Err()
		}
		err := s.withResets(func() error {
			// Another process could have claimed, changed or unmarked it.
			cfg, _, err := s.Load()
			if err != nil {
				return err
			}
			a, _ := cfg.Find(w.name)
			plan, ok := a.ScheduledResets[w.id]
			now := s.now()
			if !ok || !a.PlannedResets[w.id] || now.Before(resetDueAt(plan)) {
				return nil
			}
			if now.Before(plan.ExpiresAt) {
				late := started.After(plan.At) || now.Sub(plan.At) > 5*time.Second
				_, err = s.consume(ctx, w.name, w.id, claimReason{scheduled: true, late: late})
				if err == nil || ctx.Err() != nil {
					return ctx.Err()
				}
			}
			return s.scheduleFailure(w.name, w.id, plan, err)
		})
		if err != nil {
			errs = append(errs, err)
		}
	}
	return next, errors.Join(errs...)
}

func (s Store) scheduleFailure(name, id string, plan accountpool.ResetSchedule, cause error) error {
	now := s.now()
	return s.Update(now, func(cfg *Config, _ *State) ([]Event, error) {
		for i := range cfg.Accounts {
			a := &cfg.Accounts[i]
			// A successful claim removes the schedule before the usage reread.
			if a.Name != name || a.ScheduledResets[id] != plan {
				continue
			}
			message := fmt.Sprintf("scheduled reset failed for credit %s before expiry", id)
			if cause == nil || !now.Before(plan.ExpiresAt) || errors.Is(cause, errRedeemed) {
				if errors.Is(cause, errRedeemed) {
					message += " (already redeemed)"
				} else {
					message += " (expired)"
				}
				delete(a.ScheduledResets, id)
				delete(a.PlannedResets, id)
			} else {
				previous := plan.Failure
				// Never include provider diagnostics or local paths in events.
				switch {
				case errors.Is(cause, errNothingToReset):
					plan.Failure = errNothingToReset.Error()
				case errors.Is(cause, errNoCredit):
					plan.Failure = errNoCredit.Error()
				default:
					plan.Failure = "Codex did not confirm the reset"
				}
				plan.RetryAt = now.Add(30 * time.Second)
				if !plan.RetryAt.Before(plan.ExpiresAt) {
					plan.RetryAt = now.Add(2 * time.Second)
				}
				a.ScheduledResets[id] = plan
				if previous == plan.Failure {
					return nil, nil
				}
				message += " — " + plan.Failure
			}
			return []Event{{At: now, Kind: EventReset, Account: name, Group: QuotaGroupCodex, Text: message}}, nil
		}
		return nil, nil
	})
}
