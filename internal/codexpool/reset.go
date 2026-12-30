package codexpool

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/nklisch/peeragent/internal/accountpool"
)

// Serialize consent changes and redemptions across workers and the page.
// Never hold pool.lock over a Codex request.
func (s Store) withResets(fn func() error) error {
	return s.Wait.Lock(s.Store.Path("resets.lock"), fn)
}

func (s Store) PlanReset(name, id string, planned bool) error {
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
				if !planned {
					delete(a.PlannedResets, id)
					delete(a.ScheduledResets, id)
					return nil, nil
				}
				for _, c := range st.Account(name).AvailableCredits(now) {
					if c.ID == id {
						if a.PlannedResets == nil {
							a.PlannedResets = map[string]bool{}
						}
						a.PlannedResets[id] = true
						return nil, nil
					}
				}
				return nil, errors.New("reset credit unavailable or expired")
			}
			return nil, errors.New("account not found")
		})
	})
}

var (
	errRedeemed       = errors.New("reset already redeemed")
	errNothingToReset = errors.New("No eligible window to reset (no credit spent)")
	errNoCredit       = errors.New("No reset credit available")
)

// ClaimReset is the explicit page action. An empty ID lets Codex select a credit.
func (s Store) ClaimReset(ctx context.Context, name, id string) (string, error) {
	var line string
	err := s.withResets(func() error {
		var err error
		line, err = s.consume(ctx, name, id, claimReason{})
		return err
	})
	return line, err
}

type claimReason struct {
	job       *accountpool.Ask
	scheduled bool
	late      bool
}

func (s Store) consume(ctx context.Context, name, id string, reason claimReason) (string, error) {
	if err := s.Store.Require(name); err != nil {
		return "", err
	}
	if (reason.job != nil || reason.scheduled) && strings.TrimSpace(id) == "" {
		return "", errors.New("automatic reset needs a specific credit")
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	resetCtx, cancel := context.WithTimeout(ctx, quotaLimits.Probe)
	defer cancel()
	res, err := resetCodex(resetCtx, s.AccountDir(name), id)
	if err != nil {
		return "", fmt.Errorf("claim reset on %s: Codex did not confirm the reset", name)
	}
	line := fmt.Sprintf("Claimed a usage reset credit on %s", name)
	var outcome error
	switch res.Outcome {
	case "nothingToReset":
		line, outcome = errNothingToReset.Error(), errNothingToReset
	case "noCredit":
		line, outcome = errNoCredit.Error(), errNoCredit
	case "alreadyRedeemed":
		line, outcome = "Reset already redeemed", errRedeemed
	case "reset":
		now := s.now()
		err = s.Update(now, func(cfg *Config, st *State) ([]Event, error) {
			*st = st.Clone()
			e := Event{At: now, Kind: EventReset, Account: name, Group: QuotaGroupCodex, Text: "claimed a Codex usage reset credit"}
			if reason.scheduled {
				e.Text = fmt.Sprintf("automatically used credit %s before expiry", id)
				if reason.late {
					e.Text += " (late)"
				}
			} else if ask := reason.job; ask != nil {
				e.Job, e.Model = ask.Job, ask.Model
				job := "job " + ask.Job
				if ask.Job == "" {
					job = "a foreground " + ask.Model + " job"
				}
				e.Text = fmt.Sprintf("automatically used credit %s at the usage limit for %s", id, job)
				if ask.Model == "" && ask.Job == "" {
					e.Text = fmt.Sprintf("automatically used credit %s at the usage limit during refresh", id)
				}
			}
			for i := range cfg.Accounts {
				if cfg.Accounts[i].Name == name {
					delete(cfg.Accounts[i].PlannedResets, id)
					delete(cfg.Accounts[i].ScheduledResets, id)
					a := st.Account(name)
					g := a.Groups[QuotaGroupCodex]
					g.HeldAt, g.HeldUntil = time.Time{}, time.Time{}
					g.FreeSince, g.FreeReads = time.Time{}, 0
					g.Stop, g.Model = "", ""
					g.Quota, g.NewestRead = nil, now
					a.Groups[QuotaGroupCodex] = g
					a.ResetOptions = nil
					st.Accounts[name] = a
				}
			}
			return []Event{e}, nil
		})
		if err != nil {
			return "", err
		}
	default:
		return "", errors.New("unexpected Codex reset result")
	}
	// Even an already-redeemed credit means the cached offer may have changed.
	refreshErr := s.refreshOnly(ctx, name)
	if reason.scheduled && outcome != nil {
		return "", errors.Join(outcome, refreshErr)
	}
	if refreshErr != nil {
		return "", fmt.Errorf("%s. %w", line, refreshErr)
	}
	if res.Outcome == "reset" && id == "" {
		// The manual button lets Codex choose. Only the fresh offer list
		// identifies which scheduled credit, if any, it consumed.
		now := s.now()
		err = s.Update(now, func(cfg *Config, st *State) ([]Event, error) {
			state := st.Account(name)
			if !state.UsageFailedAt.IsZero() {
				return nil, nil
			}
			available := state.AvailableCredits(now)
			for i := range cfg.Accounts {
				a := &cfg.Accounts[i]
				if a.Name != name {
					continue
				}
				for key := range a.ScheduledResets {
					if !slices.ContainsFunc(available, func(c ResetCredit) bool { return c.ID == key }) {
						delete(a.ScheduledResets, key)
						delete(a.PlannedResets, key)
					}
				}
			}
			return nil, nil
		})
		if err != nil {
			return line, err
		}
	}
	if res.Outcome == "noCredit" {
		return "", errNoCredit
	}
	return line, nil
}

// Read before a refusal, and before spending a marked account's credit
// even when another account can take the job.
func (s Store) beforeChoice(ctx context.Context, ask accountpool.Ask) (accountpool.Ask, error) {
	cfg, st, err := s.Load()
	if err != nil {
		return ask, err
	}
	now := s.now()
	d := Choose(cfg, st, Request{Model: ask.Model, Only: ask.Only, Prefer: ask.Prefer, Tried: ask.Tried}, now)
	for _, a := range cfg.Accounts {
		if !a.Enabled || ask.Only != "" && a.Name != ask.Only || ask.Only == "" && !a.Automatic {
			continue
		}
		state := st.Account(a.Name)
		_, marked := state.PlannedCredit(a, now)
		if (!marked && d.Refusal == nil) || state.SignInBlocked() || !state.HeldFor(Spec, a, QuotaGroupCodex, now, true) {
			continue
		}
		// One account's error says nothing of the next: another may have refilled. With none free, the choice after this
		// refuses for the pool and says when it is back.
		if err := s.refreshOnly(ctx, a.Name); err != nil {
			if ctx.Err() != nil {
				return ask, err
			}
			continue
		}
		if err := s.usePlan(ctx, a.Name, ask); err != nil && ctx.Err() != nil {
			return ask, err
		}
		_, current, err := s.Load()
		if err != nil {
			return ask, err
		}
		if current.Account(a.Name).AvailableFor(Spec, a, QuotaGroupCodex, s.now(), ask.Only == "") {
			ask.Tried = slices.DeleteFunc(slices.Clone(ask.Tried), func(t string) bool { return t == a.Name })
		}
	}
	return ask, nil
}

func (s Store) usePlan(ctx context.Context, name string, ask accountpool.Ask) error {
	// Recheck under the redemption lock so a concurrent job, unmark or refresh
	// can revoke the decision. A provider error alone cannot authorize a claim.
	return s.withResets(func() error {
		cfg, st, err := s.Load()
		if err != nil {
			return err
		}
		a, ok := cfg.Find(name)
		state := st.Account(name)
		now := s.now()
		if !ok || !a.Enabled || state.SignInBlocked() || !state.LowForAccount(Spec, a, QuotaGroupCodex, now) {
			return nil
		}
		c, ok := state.PlannedCredit(a, now)
		if !ok {
			return nil
		}
		_, err = s.consume(ctx, name, c.ID, claimReason{job: &ask})
		return err
	})
}
