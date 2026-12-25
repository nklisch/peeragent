package claudepool

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/nklisch/peeragent/internal/accountpool"
)

const general = "claude"

var spec = &accountpool.Spec{
	Provider: general, DisplayName: "Claude", CommandName: "claude-pool",
	RootEnv: "PEERAGENT_CLAUDE_POOL_DIR", DefaultSubdir: "claude-pool",
	Groups: []string{general}, QuotaReadable: func() bool { return true },
}

type Store struct{ accountpool.Store }

func Open() (Store, error) {
	root, err := accountpool.DefaultRoot(spec)
	return Store{accountpool.Store{Root: root, Spec: spec}}, err
}

func model(key string) bool {
	switch key {
	case "fable", "opus", "sonnet", "haiku":
		return true
	}
	return false
}

func valid(name string) bool { return accountpool.ValidName(name) && !strings.Contains(name, "@") }

// Login relies on Claude Code opening the local browser. Its output,
// including any fallback authorization URL, stays out of the page and logs.
func (s Store) Login(ctx context.Context, name string, add bool) error {
	if !valid(name) {
		return errors.New("choose a short label without an email address")
	}
	err := s.login(ctx, name, add)
	if err == nil {
		_, _ = s.Probe(ctx, name)
	}
	return err
}

func (s Store) login(ctx context.Context, name string, add bool) error {
	var res accountpool.Reservation
	var source string
	now := time.Now().UTC()
	err := s.Update(now, func(cfg *accountpool.Config, st *accountpool.State) ([]accountpool.Event, error) {
		if s.moving() {
			return nil, interrupted
		}
		if cfg.Has(name) == add {
			return nil, errors.New("choose a new label to add an account or sign in again on its row")
		}
		if !add {
			if a, ok := cfg.Find(name); ok && a.Claude != nil {
				source = a.Claude.Source
			}
			if !st.Account(name).Probing(now).IsZero() {
				return nil, fmt.Errorf("a usage read is already running for %s", name)
			}
			*st, res = accountpool.ReserveProbe(*st, name, now.Add(nativeLease))
		}
		return nil, nil
	})
	if err != nil {
		return err
	}
	var stopRenew func()
	var currentRes func() accountpool.Reservation
	released := false
	if !res.IsZero() {
		stopRenew, currentRes = s.StartReservationHeartbeat(res, nativeLease)
		defer func() {
			stopRenew()
			if !released {
				_ = s.ReleaseReservation(currentRes())
			}
		}()
	}
	dir := s.ManagedAccountDir(name)
	if add {
		if err = os.MkdirAll(s.Path("accounts"), 0700); err != nil {
			return err
		}
		if err = os.Mkdir(dir, 0700); err != nil {
			return errors.New("that account folder already exists")
		}
	}
	loginCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	if err := s.browserLogin(loginCtx, name, s.expectedLogin(name, source)); err != nil {
		if add {
			os.RemoveAll(dir)
		}
		return err
	}
	if stopRenew != nil {
		stopRenew()
		res = currentRes()
	}
	now = time.Now().UTC()
	err = s.Update(now, func(cfg *accountpool.Config, st *accountpool.State) ([]accountpool.Event, error) {
		if s.moving() {
			return nil, interrupted
		}
		if add && !cfg.Has(name) {
			cfg.Accounts = append(cfg.Accounts, accountpool.Account{Name: name, Enabled: true, Automatic: true, Priority: len(cfg.Accounts)})
		}
		*st = st.Clone()
		st.Accounts[name] = accountpool.AccountState{}
		return []accountpool.Event{{Kind: accountpool.EventSignedIn, At: now, Account: name}}, nil
	})
	if err == nil {
		released = true
	}
	return err
}

// MarkCanceled is local bookkeeping. Disable the row in the same pool
// update so even a pinned session stops using it. Enable restores it.
func (s Store) MarkCanceled(name string) error {
	now := time.Now().UTC()
	return s.Update(now, func(cfg *accountpool.Config, _ *accountpool.State) ([]accountpool.Event, error) {
		for i := range cfg.Accounts {
			a := &cfg.Accounts[i]
			if a.Name != name {
				continue
			}
			if a.Claude == nil {
				a.Claude = &accountpool.ClaudeOptions{}
			}
			a.Claude.Canceled = true
			a.Enabled = false
			return []accountpool.Event{{At: now, Kind: accountpool.EventDisabled, Account: name, Text: "Marked subscription canceled"}}, nil
		}
		return nil, errors.New("unknown Claude account")
	})
}

const interval = 5 * time.Minute

// signInRetry is how often an account marked as needing sign-in is tried with
// a usage read: a sign-in outage at the provider marks accounts whose login is
// good. A signed-out account has no login to try.
const signInRetry = 2 * interval

func (s Store) signInRetryDue(name string, a accountpool.AccountState, now time.Time) bool {
	return !a.NeedsSignIn.IsZero() && a.NeedsVerification == nil && now.Sub(a.NeedsSignIn) >= signInRetry &&
		now.Sub(a.QuotaProbedAt) >= signInRetry && !missingLogin(s.ManagedAccountDir(name))
}

func (s Store) Probe(ctx context.Context, name string) (bool, error) {
	if !valid(name) {
		return false, errors.New("invalid label")
	}
	return s.probe(ctx, name, false)
}

// Refresh reads subscription usage now, skipping only the idle probe interval.
// It refuses when sign-in has lapsed, while the provider asked to wait, or
// while another operation is already running on the account.
func (s Store) Refresh(ctx context.Context, name string) error {
	if !valid(name) {
		return errors.New("invalid label")
	}
	_, err := s.probe(ctx, name, true)
	return err
}

func (s Store) probe(ctx context.Context, name string, force bool) (bool, error) {
	now := time.Now().UTC()
	var res accountpool.Reservation
	err := s.Update(now, func(cfg *accountpool.Config, st *accountpool.State) ([]accountpool.Event, error) {
		if s.moving() {
			return nil, interrupted
		}
		acc, ok := cfg.Find(name)
		if !ok {
			if force {
				return nil, fmt.Errorf("no account named %q", name)
			}
			return nil, nil
		}
		a := st.Account(name)
		if !force {
			if !acc.Enabled || a.SignInBlocked() && !s.signInRetryDue(name, a, now) || a.Cooling(now) || a.UsageWaiting(now) || !a.Probing(now).IsZero() || now.Sub(a.QuotaProbedAt) < interval {
				return nil, nil
			}
		} else {
			if a.SignInBlocked() {
				return nil, fmt.Errorf("%s needs sign-in", name)
			}
			if a.Cooling(now) {
				return nil, accountpool.CoolingError(name, a.CooldownUntil, a.CooldownReason, now)
			}
			if a.UsageWaiting(now) {
				return nil, &accountpool.UsageWaitError{Provider: "Claude", Account: name, Until: a.UsageRetryAt, Now: now}
			}
			if !a.Probing(now).IsZero() {
				return nil, fmt.Errorf("a usage read is already running for %s", name)
			}
		}
		*st, res = accountpool.ReserveProbe(*st, name, now.Add(nativeLease))
		if !force {
			a = st.Account(name)
			a.QuotaProbedAt = now
			st.Accounts[name] = a
		}
		return nil, nil
	})
	if err != nil || res.IsZero() {
		return false, err
	}
	released := false
	defer func() {
		if !released {
			_ = s.ReleaseReservation(res)
		}
	}()
	dir := s.ManagedAccountDir(name)
	windows, err := readUsage(ctx, dir)
	if ctx.Err() != nil {
		if relErr := s.ReleaseReservation(res); relErr != nil {
			return false, relErr
		}
		released = true
		return false, ctx.Err()
	}
	if err != nil {
		var rlErr *usageRateLimitError
		if errors.As(err, &rlErr) || errors.Is(err, rateLimited) {
			var delay time.Duration
			if rlErr != nil {
				delay = rlErr.delay
			}
			at := time.Now().UTC()
			var waitUntil time.Time
			if upErr := s.Update(at, func(cfg *accountpool.Config, st *accountpool.State) ([]accountpool.Event, error) {
				if !cfg.Has(name) {
					return nil, nil
				}
				*st = st.Clone()
				a := st.Account(name)
				if a.OwnsProbe(res) {
					a.QuotaProbing, a.QuotaProbingOwner = time.Time{}, ""
				}
				a, waitUntil = accountpool.RecordUsageWait(a, delay, at)
				st.Accounts[name] = a
				return nil, nil
			}); upErr != nil {
				return false, upErr
			}
			released = true
			return false, &accountpool.UsageWaitError{Provider: "Claude", Account: name, Until: waitUntil, Now: at}
		}
		if missingLogin(dir) {
			at := time.Now().UTC()
			if upErr := s.Update(at, func(cfg *accountpool.Config, st *accountpool.State) ([]accountpool.Event, error) {
				if !cfg.Has(name) {
					return nil, nil
				}
				*st = st.Clone()
				a := st.Account(name)
				owns := a.OwnsProbe(res)
				if owns {
					a.QuotaProbing, a.QuotaProbingOwner = time.Time{}, ""
					a.NeedsSignIn = at
					st.Accounts[name] = a
				}
				return nil, nil
			}); upErr != nil {
				return false, upErr
			}
			released = true
			return false, signIn
		}
		if relErr := s.ReleaseReservation(res); relErr != nil {
			return false, relErr
		}
		released = true
		return false, err
	}
	finishAt := time.Now().UTC()
	err = s.Update(finishAt, func(cfg *accountpool.Config, st *accountpool.State) ([]accountpool.Event, error) {
		if !cfg.Has(name) {
			return nil, nil
		}
		*st = st.Clone()
		a := st.Account(name)
		owns := a.OwnsProbe(res)
		if owns {
			a.QuotaProbing, a.QuotaProbingOwner = time.Time{}, ""
		}
		a.QuotaProbedAt = finishAt
		// The read used this login, so a mark older than the read is wrong.
		if !a.NeedsSignIn.After(now) {
			a.NeedsSignIn = time.Time{}
		}
		st.Accounts[name] = a
		recordWindows(st, name, windows, accountpool.QuotaFromProbe, finishAt)
		return nil, nil
	})
	if err == nil {
		released = true
	}
	return err == nil, err
}

func (s Store) Limit(name, key string, value int) error {
	if key == "5h" {
		_, err := s.SetThresholds(name, accountpool.Thresholds{Stop5h: &value})
		return err
	}
	if key == "weekly" {
		_, err := s.SetThresholds(name, accountpool.Thresholds{StopWeekly: &value})
		return err
	}
	if (!model(key) && key != "apps") || value < 0 || value > 100 {
		return errors.New("invalid window or limit")
	}
	return s.Update(time.Now().UTC(), func(cfg *accountpool.Config, st *accountpool.State) ([]accountpool.Event, error) {
		for i := range cfg.Accounts {
			a := &cfg.Accounts[i]
			if a.Name == name {
				if a.WindowLimits == nil {
					a.WindowLimits = map[string]int{}
				}
				a.WindowLimits[key] = value
				return nil, nil
			}
		}
		return nil, errors.New("unknown Claude account")
	})
}
