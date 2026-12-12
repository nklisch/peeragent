package codexpool

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/nklisch/peeragent/internal/accountpool"
	"github.com/nklisch/peeragent/internal/jobs"
)

// Serialize consent changes and redemptions across workers and the page.
// Never hold pool.lock over a Codex request.
func (s Store) withResets(fn func() error) error {
	return jobs.WithFileLock(s.base().Path("resets.lock"), fn)
}

func availableCredits(a AccountState, now time.Time) []ResetCredit {
	var credits []ResetCredit
	if a.ResetOptions != nil && a.ResetOptions.AvailableResets > 0 {
		for _, c := range a.ResetOptions.ResetCredits {
			if c.ID != "" && strings.TrimSpace(c.ID) == c.ID && (c.Status == "" || c.Status == "available") && (c.ExpiresAt.IsZero() || now.Before(c.ExpiresAt)) {
				credits = append(credits, c)
			}
		}
	}
	return credits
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
					return nil, nil
				}
				for _, c := range availableCredits(st.Account(name), now) {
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

// ClaimReset is the explicit page action. An empty ID lets Codex select a credit.
func (s Store) ClaimReset(ctx context.Context, name, id string) (string, error) {
	var line string
	err := s.withResets(func() error {
		var err error
		line, err = s.consume(ctx, name, id, nil)
		return err
	})
	return line, err
}

func (s Store) consume(ctx context.Context, name, id string, ask *accountpool.Ask) (string, error) {
	if err := s.base().Require(name); err != nil {
		return "", err
	}
	if ask != nil && strings.TrimSpace(id) == "" {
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
	switch res.Outcome {
	case "nothingToReset":
		line = "No eligible window to reset (no credit spent)"
	case "noCredit":
		line = "No reset credit available"
	case "alreadyRedeemed":
		line = "Reset already redeemed"
	case "reset":
		now := s.now()
		err = s.Update(now, func(cfg *Config, st *State) ([]Event, error) {
			e := Event{At: now, Kind: EventReset, Account: name, Group: QuotaGroupCodex, Text: "claimed a Codex usage reset credit"}
			if ask != nil {
				e.Job, e.Model = ask.Job, ask.Model
				job := "job " + ask.Job
				if ask.Job == "" {
					job = "a foreground " + ask.Model + " job"
				}
				e.Text = fmt.Sprintf("automatically used credit %s after a usage limit blocked %s", id, job)
			}
			for i := range cfg.Accounts {
				if cfg.Accounts[i].Name == name {
					delete(cfg.Accounts[i].PlannedResets, id)
					a := st.Account(name)
					g := a.Groups[QuotaGroupCodex]
					g.HeldUntil, g.Stop, g.Model = time.Time{}, "", ""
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
	if err := s.Refresh(ctx, name); err != nil {
		return "", fmt.Errorf("%s. %w", line, err)
	}
	if res.Outcome == "noCredit" {
		return "", errors.New(line)
	}
	return line, nil
}

func (s Store) recoverRefusal(ctx context.Context, ask accountpool.Ask) (accountpool.Ask, error) {
	err := s.withResets(func() error {
		cfg, st, err := s.Load()
		if err != nil {
			return err
		}
		// A prior attempt can be retried only after a confirmed reset.
		refreshed := map[string]bool{}
		for _, a := range cfg.Accounts {
			if !a.Enabled || (ask.Only != "" && ask.Only != a.Name) || (ask.Only == "" && !a.Automatic) {
				continue
			}
			state := st.Account(a.Name)
			if state.HeldFor(Spec, a, QuotaGroupCodex, s.now(), ask.Only == "") && !state.SignInBlocked() {
				if err := s.Refresh(ctx, a.Name); err != nil {
					return err
				}
				refreshed[a.Name] = true
			}
		}
		cfg, st, err = s.Load()
		if err != nil {
			return err
		}
		now := s.now()
		for name := range refreshed {
			a, ok := cfg.Find(name)
			if ok && st.Account(name).AvailableFor(Spec, a, QuotaGroupCodex, now, ask.Only == "") {
				ask.Tried = without(ask.Tried, name)
				return nil
			}
		}
		// A pin or a previous attempt is not permission to spend when another
		// account could serve this group. Recheck the entire pool after the reads.
		_, ready := accountpool.AutomaticCandidates(Spec, cfg, st, QuotaGroupCodex, nil, now)
		if len(ready) > 0 {
			return nil
		}
		var name string
		var first ResetCredit
		for _, a := range cfg.Accounts {
			state := st.Account(a.Name)
			if !refreshed[a.Name] || !a.Enabled || (ask.Only == "" && !a.Automatic) || state.SignInBlocked() || state.Cooling(now) {
				continue
			}
			// A job stop alone can be a different provider restriction.
			// Never spend until the refreshed usage confirms the limit.
			if state.DryUntilFor(Spec, a, QuotaGroupCodex, now, ask.Only == "").IsZero() {
				continue
			}
			for _, c := range availableCredits(state, now) {
				if a.PlannedResets[c.ID] && (name == "" || !c.ExpiresAt.IsZero() && (first.ExpiresAt.IsZero() || c.ExpiresAt.Before(first.ExpiresAt))) {
					name, first = a.Name, c
				}
			}
		}
		if name == "" {
			return nil
		}
		if _, err = s.consume(ctx, name, first.ID, &ask); err != nil {
			return err
		}
		ask.Tried = without(ask.Tried, name)
		return nil
	})
	return ask, err
}

func without(tried []string, name string) []string {
	return slices.DeleteFunc(slices.Clone(tried), func(t string) bool { return t == name })
}
