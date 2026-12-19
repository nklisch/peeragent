package agypool

import (
	"context"
	"fmt"
	"io"
	"time"

	"github.com/nklisch/peeragent/internal/accountpool"
	"github.com/nklisch/peeragent/internal/gemini"
)

// SignInIO is how a sign-in talks to whoever runs it: the terminal or the page.
type SignInIO struct {
	Code   io.Reader
	Output io.Writer
	OnLink func(link string)
}

// AddOptions are add's choices.
type AddOptions struct {
	Name        string
	Priority    int
	PrioritySet bool
	Manual      bool
}

// SignInResult is what a sign-in did.
type SignInResult struct {
	Name      string
	FromEmail bool
	Existing  string
	Twin      string
	Outcome   gemini.Outcome
}

func (s Store) now() time.Time { return time.Now().UTC() }

// Add signs a new account in, tests it and names it.
func (s Store) Add(ctx context.Context, via SignInIO, opts AddOptions) (SignInResult, error) {
	var result SignInResult
	if opts.Name != "" {
		cfg, _, err := s.Load()
		if err != nil {
			return result, err
		}
		if cfg.Has(opts.Name) {
			return result, fmt.Errorf("%s is already in the pool; sign it in again with `peeragent agy-pool login %s`", opts.Name, opts.Name)
		}
	}
	dir, err := s.PrepareNew()
	if err != nil {
		return result, err
	}
	adopted := false
	defer func() {
		if !adopted {
			_ = s.Discard(dir)
		}
	}()
	email, err := s.login(ctx, dir, via)
	if err != nil {
		return result, fmt.Errorf("%w; nothing was added", err)
	}
	var readings *Readings
	result.Outcome, readings = s.test(ctx, dir)
	if email == "" {
		email = gemini.AccountEmail(dir)
	}
	now := s.now()
	err = s.Update(now, func(cfg *Config, st *State) ([]Event, error) {
		if prior, ok := cfg.WithEmail(email); ok {
			result.Existing = prior.Name
			return nil, nil
		}
		name := opts.Name
		if name == "" {
			name, result.FromEmail = NameFor(*cfg, email)
		}
		if cfg.Has(name) {
			return nil, fmt.Errorf("%s is already in the pool; nothing was added", name)
		}
		if err := s.Adopt(dir, name); err != nil {
			return nil, err
		}
		adopted = true
		result.Name = name
		priority := 0
		for _, account := range cfg.Accounts {
			priority = max(priority, account.Priority+1)
		}
		if opts.PrioritySet {
			priority = opts.Priority
		}
		cfg.Accounts = append(cfg.Accounts, Account{Name: name, Priority: priority, Enabled: true, Automatic: !opts.Manual, Email: email})
		*st = SignedIn(*st, name)
		events := []Event{{At: now, Kind: EventAdded, Account: name}, {At: now, Kind: EventSignedIn, Account: name}}
		return append(events, recordTest(st, name, result.Outcome, readings, now)...), nil
	})
	return result, err
}

// SignIn signs an account of the pool in again, tests it and keeps the email.
func (s Store) SignIn(ctx context.Context, name string, via SignInIO) (SignInResult, error) {
	result := SignInResult{Name: name}
	res, err := s.reserveAccount(s.now(), name, quotaLimits.probing,
		fmt.Sprintf("a job is running on %s; wait for it to finish before signing in again", name), nil)
	if err != nil {
		return result, err
	}
	stopRenew, currentRes := s.base().StartReservationHeartbeat(res, quotaLimits.probing)
	released := false
	defer func() {
		stopRenew()
		if !released {
			_ = s.base().ReleaseReservation(currentRes())
		}
	}()
	if err := s.Prepare(name); err != nil {
		return result, err
	}
	dir := s.AccountDir(name)
	email, err := s.login(ctx, dir, via)
	if err != nil {
		now := s.now()
		_ = s.Update(now, func(*Config, *State) ([]Event, error) {
			return []Event{{At: now, Kind: EventSignInFailed, Account: name, Text: err.Error()}}, nil
		})
		return result, fmt.Errorf("%w; try again with `peeragent agy-pool login %s`", err, name)
	}
	var readings *Readings
	result.Outcome, readings = s.test(ctx, dir)
	if email == "" {
		email = gemini.AccountEmail(dir)
	}
	stopRenew()
	finalRes := currentRes()
	now := s.now()
	err = s.Update(now, func(cfg *Config, st *State) ([]Event, error) {
		if prior, ok := cfg.WithEmail(email); ok && prior.Name != name {
			result.Twin = prior.Name
		}
		for i := range cfg.Accounts {
			if cfg.Accounts[i].Name == name && email != "" {
				cfg.Accounts[i].Email = email
			}
		}
		*st = st.Clone()
		account := st.Account(name)
		if account.OwnsProbe(finalRes) {
			account.QuotaProbing, account.QuotaProbingOwner = time.Time{}, ""
			st.Accounts[name] = account
		}
		*st = SignedIn(*st, name)
		events := []Event{{At: now, Kind: EventSignedIn, Account: name}}
		return append(events, recordTest(st, name, result.Outcome, readings, now)...), nil
	})
	if err == nil {
		released = true
	}
	return result, err
}

func (s Store) login(ctx context.Context, dir string, via SignInIO) (string, error) {
	output := via.Output
	if output == nil {
		output = io.Discard
	}
	return gemini.Login(ctx, gemini.LoginOptions{GeminiDir: dir, Code: via.Code, Output: output, OnLink: via.OnLink})
}

// Test opens a session on the account without a prompt, reads its quota, and records both.
func (s Store) Test(ctx context.Context, name string) (gemini.Outcome, error) {
	res, err := s.reserveAccount(s.now(), name, quotaLimits.probing,
		fmt.Sprintf("a job is running on %s; wait for it to finish before testing", name), nil)
	if err != nil {
		return gemini.Outcome{}, err
	}
	released := false
	defer func() {
		if !released {
			_ = s.base().ReleaseReservation(res)
		}
	}()
	end := res.Until.Add(-quotaLimits.stop)
	if limit := time.Now().Add(quotaLimits.probe); limit.Before(end) {
		end = limit
	}
	if time.Until(end) <= 0 {
		if err := s.base().ReleaseReservation(res); err != nil {
			return gemini.Outcome{}, err
		}
		released = true
		return gemini.Outcome{}, errProbeExpired
	}
	testCtx, cancel := context.WithDeadline(ctx, end)
	defer cancel()
	outcome, readings := s.test(testCtx, s.AccountDir(name))
	if ctx.Err() != nil {
		if err := s.base().ReleaseReservation(res); err != nil {
			return gemini.Outcome{}, err
		}
		released = true
		return gemini.Outcome{}, ctx.Err()
	}
	now := s.now()
	err = s.Update(now, func(cfg *Config, st *State) ([]Event, error) {
		if !cfg.Has(name) {
			return nil, nil
		}
		*st = st.Clone()
		account := st.Account(name)
		owns := account.OwnsProbe(res)
		if owns {
			account.QuotaProbing, account.QuotaProbingOwner = time.Time{}, ""
			st.Accounts[name] = account
		}
		if (outcome.Kind == gemini.KindSignIn || outcome.Kind == gemini.KindVerification) && !owns {
			return nil, nil
		}
		return recordTest(st, name, outcome, readings, now), nil
	})
	if err == nil {
		released = true
	}
	return outcome, err
}

func (s Store) test(ctx context.Context, dir string) (gemini.Outcome, *Readings) {
	if !QuotaReadable() {
		return probeAgy(ctx, dir, nil), nil
	}
	var readings *Readings
	outcome := probeAgy(ctx, dir, func(ctx context.Context, read gemini.ReadUsage) {
		up, cancel := context.WithTimeout(ctx, quotaLimits.up)
		defer cancel()
		r, err := readWhenUp(up, read)
		if err == nil {
			readings = &r
		}
		s.noteUnreadable(err, "", s.now())
	})
	return outcome, readings
}

func recordTest(st *State, name string, outcome gemini.Outcome, readings *Readings, now time.Time) []Event {
	events := recordProbe(st, name, outcome, now)
	if readings != nil {
		*st = ApplyQuota(*st, name, *readings, QuotaFromProbe, now)
		account := st.Account(name)
		account.QuotaProbedAt = now
		st.Accounts[name] = account
	}
	return events
}

// QuotaLine is the account's quota in one line, as a test reports it.
func QuotaLine(st State, name string, now time.Time) string {
	return accountpool.QuotaLine(Spec, st, name, now)
}

func clock(at, now time.Time) string {
	local, today := at.Local(), now.Local()
	if local.YearDay() == today.YearDay() && local.Year() == today.Year() {
		return local.Format("15:04")
	}
	if at.Sub(now) < 6*24*time.Hour {
		return local.Format("Mon 15:04")
	}
	return local.Format("Jan 2 15:04")
}

// TestedLine is what a passing test of the account says.
func (s Store) TestedLine(name string) string {
	line := "Tested " + name + ": signed in and working."
	if _, st, err := s.Load(); err == nil {
		if quota := QuotaLine(st, name, s.now()); quota != "" {
			line += " " + quota
		}
	}
	return line
}

func recordProbe(st *State, name string, outcome gemini.Outcome, now time.Time) []Event {
	switch outcome.Kind {
	case gemini.KindSuccess:
		*st = SignedIn(*st, name)
	case gemini.KindSignIn, gemini.KindVerification:
		var events []Event
		*st, events = Observe(*st, name, "", outcome, "", now)
		return events
	}
	return []Event{{At: now, Kind: EventTested, Account: name, Text: outcome.Message}}
}

// ProbeError is nil when a test found the account working, else what is wrong.
func ProbeError(name string, outcome gemini.Outcome) error {
	switch outcome.Kind {
	case gemini.KindSuccess:
		return nil
	case gemini.KindSignIn:
		return fmt.Errorf("%s is not signed in (%s); sign it in with `peeragent agy-pool login %s`", name, outcome.Message, name)
	case gemini.KindVerification:
		return fmt.Errorf("Google wants %s verified (%s); then run `peeragent agy-pool login %s`", name, outcome.Message, name)
	}
	message := outcome.Message
	if message == "" {
		message = "agy stopped without an answer"
	}
	return fmt.Errorf("testing %s failed: %s", name, message)
}

// SetEnabled lets jobs choose the account, or stops them choosing it.
func (s Store) SetEnabled(name string, enabled bool) (string, error) {
	return s.base().SetEnabled(name, enabled)
}

// SetPriority sets the account's priority.
func (s Store) SetPriority(name string, priority int) (string, error) {
	return s.base().SetPriority(name, priority)
}

// SetThresholds updates the account's per-window usage limits.
func (s Store) SetThresholds(name string, patch Thresholds) (string, error) {
	return s.base().SetThresholds(name, patch)
}

// Remove takes the account out of the pool and deletes its folder.
func (s Store) Remove(name string) error {
	_, err := s.base().Remove(name)
	return err
}

// Snapshot is the pool's status at now, with the jobs running on it.
func (s Store) Snapshot(now time.Time) (Status, error) {
	return s.base().Snapshot(now)
}
