package agypool

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/nklisch/peeragent/internal/gemini"
)

// The pool's account commands, shared by `peeragent agy-pool` and the page:
// each change goes through Store.Update under the lock, and each sign-in
// through agy's own code-paste flow.

// SignInIO is how a sign-in talks to whoever runs it: the terminal or the
// page. Code is agy's standard input (the code Google's page leads to);
// Output receives agy's own words; OnLink is called once with Google's link.
type SignInIO struct {
	Code   io.Reader
	Output io.Writer
	OnLink func(link string)
}

// AddOptions are add's choices: an explicit name, a priority and whether
// only jobs that name the account take it.
type AddOptions struct {
	Name        string
	Priority    int
	PrioritySet bool
	Manual      bool
}

// SignInResult is what a sign-in did.
type SignInResult struct {
	// Name is the account signed in; for an add, the name it was given.
	Name string
	// FromEmail says an add named the account after its email.
	FromEmail bool
	// Existing names the account the pool already had for the same Google
	// account: the add changed nothing.
	Existing string
	// Twin names another account that is now the same Google account.
	Twin string
	// Outcome is the test run after the sign-in.
	Outcome gemini.Outcome
}

func (s Store) now() time.Time { return time.Now().UTC() }

// Add signs a new account in, tests it and names it: by opts.Name when set,
// else by the email agy says it signed in as. Adding a Google account the
// pool already has changes nothing.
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

// SignIn signs an account of the pool in again, tests it and keeps the email
// agy names. A failed sign-in is recorded as an event.
func (s Store) SignIn(ctx context.Context, name string, via SignInIO) (SignInResult, error) {
	result := SignInResult{Name: name}
	if err := s.require(name); err != nil {
		return result, err
	}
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
		*st = SignedIn(*st, name)
		events := []Event{{At: now, Kind: EventSignedIn, Account: name}}
		return append(events, recordTest(st, name, result.Outcome, readings, now)...), nil
	})
	return result, err
}

func (s Store) login(ctx context.Context, dir string, via SignInIO) (string, error) {
	output := via.Output
	if output == nil {
		output = io.Discard
	}
	return gemini.Login(ctx, gemini.LoginOptions{GeminiDir: dir, Code: via.Code, Output: output, OnLink: via.OnLink})
}

// Test opens a session on the account without a prompt, reads its quota
// from that same agy before it stops, and records both.
func (s Store) Test(ctx context.Context, name string) (gemini.Outcome, error) {
	if err := s.require(name); err != nil {
		return gemini.Outcome{}, err
	}
	outcome, readings := s.test(ctx, s.AccountDir(name))
	now := s.now()
	err := s.Update(now, func(cfg *Config, st *State) ([]Event, error) {
		return recordTest(st, name, outcome, readings, now), nil
	})
	return outcome, err
}

// test runs agy on an account folder as a test does and, where this host
// reads quota, asks that agy for its quota summary once the session is open
// (one loopback call). A test is an explicit ask: it reads whatever the probe
// bound says, and its reading stamps the bound as a probe's does.
func (s Store) test(ctx context.Context, dir string) (gemini.Outcome, *Readings) {
	if !QuotaReadable() {
		return probeAgy(ctx, dir, nil), nil
	}
	var readings *Readings
	outcome := probeAgy(ctx, dir, func(ctx context.Context, pid int) {
		up, cancel := context.WithTimeout(ctx, quotaLimits.up)
		defer cancel()
		if r, err := readWhenUp(up, pid); err == nil {
			readings = &r
		}
	})
	return outcome, readings
}

// recordTest records a test: what agy answered, and the quota it read.
func recordTest(st *State, name string, outcome gemini.Outcome, readings *Readings, now time.Time) []Event {
	events := recordProbe(st, name, outcome, now)
	if readings != nil {
		*st = ApplyQuota(*st, name, *readings, QuotaFromProbe, now)
		account := st.account(name)
		account.QuotaProbedAt = now
		st.Accounts[name] = account
	}
	return events
}

// QuotaLine is the account's quota in one line, as a test reports it:
// "Gemini: weekly 85%, 5-hour 83%. Claude/GPT: weekly 30%, 5-hour 0% (back
// 15:52)." A group held, by a stop or an empty limit, says when it is back.
// Empty when nothing is read.
func QuotaLine(st State, name string, now time.Time) string {
	account := st.account(name)
	var parts []string
	for _, group := range Groups {
		q, ok := account.reading(group, now)
		if !ok {
			continue
		}
		var limits []string
		for _, w := range q.live(now) {
			limit := fmt.Sprintf("%s %d%%", strings.ToLower(WindowName(w.Window)), int(w.Fraction*100))
			if w.Fraction >= 1 {
				limit += " (" + NotStarted + ")"
			}
			limits = append(limits, limit)
		}
		line := groupShort(group) + ": " + strings.Join(limits, ", ")
		if back := account.holdUntil(group, now); !back.IsZero() {
			line += " (back " + clock(back, now) + ")"
		}
		parts = append(parts, line+".")
	}
	return strings.Join(parts, " ")
}

// TestedLine is what a passing test of the account says: that it works, and
// the quota it read.
func (s Store) TestedLine(name string) string {
	line := "Tested " + name + ": signed in and working."
	if _, st, err := s.Load(); err == nil {
		if quota := QuotaLine(st, name, s.now()); quota != "" {
			line += " " + quota
		}
	}
	return line
}

// groupShort is a quota group's name in a line: Gemini, Claude/GPT.
func groupShort(group string) string {
	if group == gemini.QuotaGroupNonGoogle {
		return "Claude/GPT"
	}
	return "Gemini"
}

// clock is a local time of day, with its weekday when it is not today.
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

// recordProbe changes the state by what a test of the account showed.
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

// ProbeError is nil when a test found the account working, else what is
// wrong and what to run.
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

func (s Store) require(name string) error {
	cfg, _, err := s.Load()
	if err != nil {
		return err
	}
	if !cfg.Has(name) {
		return fmt.Errorf("the account pool has no account named %s; add it with `peeragent agy-pool add`", name)
	}
	return nil
}

// SetEnabled lets jobs choose the account, or stops them choosing it, and
// returns what it did in words.
func (s Store) SetEnabled(name string, enabled bool) (string, error) {
	kind, said := EventDisabled, "Disabled "+name
	if enabled {
		kind, said = EventEnabled, "Enabled "+name
	}
	now := s.now()
	return said, s.Update(now, func(cfg *Config, st *State) ([]Event, error) {
		for i := range cfg.Accounts {
			if cfg.Accounts[i].Name == name {
				cfg.Accounts[i].Enabled = enabled
				if enabled {
					*st = st.clone()
					acc := st.account(name)
					for group, gs := range acc.Groups {
						if gs.Prime != nil && (gs.Prime.Failures > 0 || gs.Prime.Error != "") {
							gs.Prime.Failures, gs.Prime.FailedAt, gs.Prime.Error = 0, time.Time{}, ""
							if gs.Prime.empty() {
								gs.Prime = nil
							}
							acc.Groups[group] = gs
						}
					}
					st.Accounts[name] = acc
				}
				return []Event{{At: now, Kind: kind, Account: name, Text: said}}, nil
			}
		}
		return nil, fmt.Errorf("the account pool has no account named %s", name)
	})
}

// SetPriority sets the account's priority: lower is taken first among
// accounts whose resets are equally known.
func (s Store) SetPriority(name string, priority int) (string, error) {
	said := fmt.Sprintf("%s now has priority %d (lower is taken first among equals)", name, priority)
	return said, s.change(name, EventPriority, said, func(account *Account) { account.Priority = priority })
}

func (s Store) change(name, kind, said string, change func(*Account)) error {
	now := s.now()
	return s.Update(now, func(cfg *Config, _ *State) ([]Event, error) {
		for i := range cfg.Accounts {
			if cfg.Accounts[i].Name == name {
				change(&cfg.Accounts[i])
				return []Event{{At: now, Kind: kind, Account: name, Text: said}}, nil
			}
		}
		return nil, fmt.Errorf("the account pool has no account named %s", name)
	})
}

// Remove takes the account out of the pool, refusing while a job runs on it,
// and deletes its folder with its sign-in and every conversation in it.
func (s Store) Remove(name string) error {
	now := s.now()
	err := s.Update(now, func(cfg *Config, st *State) ([]Event, error) {
		if !cfg.Has(name) {
			return nil, fmt.Errorf("the account pool has no account named %s", name)
		}
		running, err := RunningJobs()
		if err != nil {
			return nil, err
		}
		if jobs := running[name]; len(jobs) > 0 {
			var ids []string
			for _, job := range jobs {
				ids = append(ids, job.JobID)
			}
			return nil, fmt.Errorf("%s has running jobs (%s); wait for them or cancel them first", name, strings.Join(ids, ", "))
		}
		kept := cfg.Accounts[:0]
		for _, account := range cfg.Accounts {
			if account.Name != name {
				kept = append(kept, account)
			}
		}
		cfg.Accounts = kept
		delete(st.Accounts, name)
		return []Event{{At: now, Kind: EventRemoved, Account: name}}, nil
	})
	if err != nil {
		return err
	}
	if err := s.RemoveFolder(name); err != nil {
		return fmt.Errorf("%s left the pool, but its folder could not be deleted: %w", name, err)
	}
	return nil
}

// Snapshot is the pool's status at now, with the jobs running on it.
func (s Store) Snapshot(now time.Time) (Status, error) {
	cfg, st, err := s.Load()
	if err != nil {
		return Status{}, err
	}
	running, err := RunningJobs()
	if err != nil {
		return Status{}, err
	}
	status := View(cfg, st, running, now)
	status.Root = s.Root
	return status, nil
}
