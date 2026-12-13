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
	err := s.withLogin(func() error { return s.login(ctx, name, add) })
	if err == nil {
		_, _ = s.Probe(ctx, name)
	}
	return err
}

func (s Store) login(ctx context.Context, name string, add bool) error {
	cfg, _, err := s.Load()
	if err != nil {
		return err
	}
	if cfg.Has(name) == add {
		return errors.New("choose a new label to add an account or sign in again on its row")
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
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	if command(ctx, dir, "auth", "login", "--claudeai").Run() != nil {
		if add {
			os.RemoveAll(dir)
		}
		return errors.New("Claude Code sign-in did not finish on this machine")
	}
	now := time.Now().UTC()
	err = s.Update(now, func(cfg *accountpool.Config, st *accountpool.State) ([]accountpool.Event, error) {
		if add && !cfg.Has(name) {
			cfg.Accounts = append(cfg.Accounts, accountpool.Account{Name: name, Enabled: true, Automatic: true, Priority: len(cfg.Accounts)})
		}
		*st = st.Clone()
		st.Accounts[name] = accountpool.AccountState{}
		return []accountpool.Event{{Kind: accountpool.EventSignedIn, At: now, Account: name}}, nil
	})
	return err
}

const interval = 5 * time.Minute

func (s Store) Probe(ctx context.Context, name string) (bool, error) {
	if !valid(name) {
		return false, errors.New("invalid label")
	}
	var ok bool
	err := s.withLogin(func() error {
		var err error
		ok, err = s.probe(ctx, name, false)
		return err
	})
	return ok, err
}

// Refresh reads subscription usage now, skipping only the idle probe interval.
// It refuses when sign-in has lapsed or while the provider asked to wait.
func (s Store) Refresh(ctx context.Context, name string) error {
	if !valid(name) {
		return errors.New("invalid label")
	}
	return s.withLogin(func() error {
		_, err := s.probe(ctx, name, true)
		return err
	})
}

func (s Store) probe(ctx context.Context, name string, force bool) (bool, error) {
	now := time.Now().UTC()
	claimed := false
	err := s.Update(now, func(cfg *accountpool.Config, st *accountpool.State) ([]accountpool.Event, error) {
		acc, ok := cfg.Find(name)
		if !ok {
			if force {
				return nil, fmt.Errorf("no account named %q", name)
			}
			return nil, nil
		}
		a := st.Account(name)
		if !force {
			if !acc.Enabled || a.SignInBlocked() || a.Cooling(now) || now.Sub(a.QuotaProbedAt) < interval {
				return nil, nil
			}
		} else {
			if a.SignInBlocked() {
				return nil, fmt.Errorf("%s needs sign-in", name)
			}
			if a.Cooling(now) {
				return nil, accountpool.CoolingError(name, a.CooldownUntil, a.CooldownReason, now)
			}
		}
		*st = st.Clone()
		a.QuotaProbedAt = now
		st.Accounts[name] = a
		claimed = true
		return nil, nil
	})
	if err != nil || !claimed {
		return false, err
	}
	dir := s.ManagedAccountDir(name)
	windows, err := readUsage(ctx, dir)
	if err != nil {
		if !errors.Is(err, rateLimited) && ctx.Err() == nil && missingLogin(dir) {
			if e := s.record(name, observation{status: 401}, time.Now().UTC()); e != nil {
				return false, e
			}
			return false, signIn
		}
		return false, err
	}
	return true, s.Update(now, func(cfg *accountpool.Config, st *accountpool.State) ([]accountpool.Event, error) {
		if !st.Account(name).QuotaProbedAt.Equal(now) {
			return nil, nil
		}
		recordWindows(st, name, windows, accountpool.QuotaFromProbe, now)
		return nil, nil
	})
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
