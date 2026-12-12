package codexpool

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/nklisch/peeragent/internal/accountpool"
)

// SignInIO connects `codex login` to the terminal or pool page.
type SignInIO struct {
	Stdin  io.Reader
	Output io.Writer
	// Passthrough hands Output Codex's own bytes for an interactive terminal;
	// otherwise Output gets plain text with terminal escapes removed.
	Passthrough bool
	// DeviceAuth signs in with a one-time code on OpenAI's device page
	// instead of a browser sign-in that calls back to this machine.
	DeviceAuth bool
	// KeepBrowserClosed stops codex from opening a browser itself.
	KeepBrowserClosed bool
	// OnPrompt receives the sign-in address and code as Codex prints them.
	OnPrompt func(SignInPrompt)
}

func (via SignInIO) login(codexHome string) LoginOptions {
	return LoginOptions{
		CodexHome:         codexHome,
		DeviceAuth:        via.DeviceAuth,
		KeepBrowserClosed: via.KeepBrowserClosed,
		Stdin:             via.Stdin,
		Output:            via.Output,
		Passthrough:       via.Passthrough,
		OnPrompt:          via.OnPrompt,
	}
}

// AddOptions are `codex-pool add`'s choices.
type AddOptions struct {
	Name        string
	Priority    int
	PrioritySet bool
	Manual      bool
}

// SignInResult describes what Add or SignIn did.
type SignInResult struct {
	Name      string
	FromEmail bool
	Existing  string
	Twin      string
	Outcome   Outcome
}

// Add creates an account home, runs `codex login`, probes the signed-in account
// and its rate limits, and records it in the pool.
func (s Store) Add(ctx context.Context, via SignInIO, opts AddOptions) (SignInResult, error) {
	var result SignInResult
	_, _ = s.EnsureAdopted()
	if opts.Name != "" {
		cfg, _, err := s.Load()
		if err != nil {
			return result, err
		}
		if cfg.Has(opts.Name) {
			return result, fmt.Errorf("%s is already in the pool; sign it in again with `peeragent codex-pool login %s`", opts.Name, opts.Name)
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
	if err := loginCodex(ctx, via.login(dir)); err != nil {
		return result, fmt.Errorf("%w; nothing was added", err)
	}
	probeCtx, cancel := context.WithTimeout(ctx, quotaLimits.Probe)
	defer cancel()
	probed, _ := probeCodex(probeCtx, dir)
	result.Outcome = probed.Outcome
	now := s.now()
	err = s.Update(now, func(cfg *Config, st *State) ([]Event, error) {
		if probed.Email != "" {
			if prior, ok := cfg.WithEmail(probed.Email); ok {
				result.Existing = prior.Name
				return nil, nil
			}
		}
		name := opts.Name
		if name == "" {
			name, result.FromEmail = NameFor(*cfg, probed.Email)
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
		cfg.Accounts = append(cfg.Accounts, Account{
			Name:      name,
			Priority:  priority,
			Enabled:   true,
			Automatic: !opts.Manual,
			Email:     probed.Email,
		})
		*st = SignedIn(*st, name)
		events := []Event{{At: now, Kind: EventAdded, Account: name}, {At: now, Kind: EventSignedIn, Account: name}}
		return append(events, recordTest(st, name, probed.Outcome, probed.Readings, now)...), nil
	})
	return result, err
}

// SignIn signs an existing pool account in again via `codex login`.
func (s Store) SignIn(ctx context.Context, name string, via SignInIO) (SignInResult, error) {
	result := SignInResult{Name: name}
	_, _ = s.EnsureAdopted()
	if err := s.base().Require(name); err != nil {
		return result, err
	}
	if err := s.Prepare(name); err != nil {
		return result, err
	}
	dir := s.AccountDir(name)
	if err := loginCodex(ctx, via.login(dir)); err != nil {
		now := s.now()
		_ = s.Update(now, func(*Config, *State) ([]Event, error) {
			return []Event{{At: now, Kind: EventSignInFailed, Account: name, Text: err.Error()}}, nil
		})
		return result, fmt.Errorf("%w; try again with `peeragent codex-pool login %s`", err, name)
	}
	probeCtx, cancel := context.WithTimeout(ctx, quotaLimits.Probe)
	defer cancel()
	probed, _ := probeCodex(probeCtx, dir)
	result.Outcome = probed.Outcome
	now := s.now()
	err := s.Update(now, func(cfg *Config, st *State) ([]Event, error) {
		if probed.Email != "" {
			if prior, ok := cfg.WithEmail(probed.Email); ok && prior.Name != name {
				result.Twin = prior.Name
			}
		}
		for i := range cfg.Accounts {
			if cfg.Accounts[i].Name == name && probed.Email != "" {
				cfg.Accounts[i].Email = probed.Email
			}
		}
		*st = SignedIn(*st, name)
		events := []Event{{At: now, Kind: EventSignedIn, Account: name}}
		return append(events, recordTest(st, name, probed.Outcome, probed.Readings, now)...), nil
	})
	return result, err
}

// Test probes an account's sign-in and rate limits without spending quota.
func (s Store) Test(ctx context.Context, name string) (Outcome, error) {
	_, _ = s.EnsureAdopted()
	if err := s.base().Require(name); err != nil {
		return Outcome{}, err
	}
	probeCtx, cancel := context.WithTimeout(ctx, quotaLimits.Probe)
	defer cancel()
	probed, _ := probeCodex(probeCtx, s.AccountDir(name))
	now := s.now()
	err := s.Update(now, func(cfg *Config, st *State) ([]Event, error) {
		if probed.Email != "" {
			for i := range cfg.Accounts {
				if cfg.Accounts[i].Name == name && cfg.Accounts[i].Email == "" {
					cfg.Accounts[i].Email = probed.Email
				}
			}
		}
		return recordTest(st, name, probed.Outcome, probed.Readings, now), nil
	})
	return probed.Outcome, err
}

// ClaimReset redeems one granted Codex rate-limit reset credit for name on
// explicit designer action (triggered from the pool page button, never
// automatically). When the reset succeeds, the account's quota and holds are
// refreshed immediately.
func (s Store) ClaimReset(ctx context.Context, name, creditID string) (string, error) {
	_, _ = s.EnsureAdopted()
	if err := s.base().Require(name); err != nil {
		return "", err
	}
	dir := s.AccountDir(name)
	resetCtx, cancel := context.WithTimeout(ctx, quotaLimits.Probe)
	defer cancel()
	res, err := resetCodex(resetCtx, dir, creditID)
	if err != nil {
		return "", fmt.Errorf("claim reset on %s: %w", name, err)
	}
	switch res.Outcome {
	case "nothingToReset":
		return fmt.Sprintf("No rate-limit window on %s is currently eligible for a reset (no credit spent)", name), nil
	case "noCredit":
		return "", fmt.Errorf("%s has no rate-limit reset credits available", name)
	case "alreadyRedeemed":
		return fmt.Sprintf("Reset for %s was already redeemed", name), nil
	case "reset":
		probeCtx, probeCancel := context.WithTimeout(ctx, quotaLimits.Probe)
		defer probeCancel()
		probed, _ := probeCodex(probeCtx, dir)
		now := s.now()
		if err := s.Update(now, func(cfg *Config, st *State) ([]Event, error) {
			if !cfg.Has(name) {
				return nil, nil
			}
			*st = st.Clone()
			acc := st.Account(name)
			if gs, ok := acc.Groups[QuotaGroupCodex]; ok {
				gs.HeldUntil, gs.Stop, gs.Model = time.Time{}, "", ""
				acc.Groups[QuotaGroupCodex] = gs
			}
			st.Accounts[name] = acc
			if probed.Readings != nil {
				*st = ApplyQuota(*st, name, *probed.Readings, QuotaFromProbe, now)
				acc = st.Account(name)
				acc.QuotaProbedAt = now
				st.Accounts[name] = acc
			}
			return []Event{{At: now, Kind: EventReset, Account: name, Group: QuotaGroupCodex, Text: "claimed a Codex usage reset credit"}}, nil
		}); err != nil {
			return "", err
		}
		line := fmt.Sprintf("Claimed a usage reset credit on %s", name)
		if _, st, err := s.Load(); err == nil {
			if q := QuotaLine(st, name, s.now()); q != "" {
				line += ". " + q
			}
		}
		return line, nil
	default:
		return fmt.Sprintf("Reset on %s returned %s", name, res.Outcome), nil
	}
}

func recordTest(st *State, name string, outcome Outcome, readings *Readings, now time.Time) []Event {
	events := recordProbe(st, name, outcome, now)
	if readings != nil {
		*st = ApplyQuota(*st, name, *readings, QuotaFromProbe, now)
		account := st.Account(name)
		account.QuotaProbedAt = now
		st.Accounts[name] = account
	}
	return events
}

func recordProbe(st *State, name string, outcome Outcome, now time.Time) []Event {
	switch outcome.Kind {
	case accountpool.KindSuccess:
		*st = SignedIn(*st, name)
	case accountpool.KindSignIn:
		var events []Event
		*st, events = Observe(*st, name, "", outcome, "", now)
		return events
	}
	return []Event{{At: now, Kind: EventTested, Account: name, Text: outcome.Message}}
}

// ProbeError is nil when a test found the account working, else what is wrong.
func ProbeError(name string, outcome Outcome) error {
	switch outcome.Kind {
	case accountpool.KindSuccess:
		return nil
	case accountpool.KindSignIn:
		return fmt.Errorf("%s is not signed in (%s); sign it in with `peeragent codex-pool login %s`", name, outcome.Message, name)
	}
	message := outcome.Message
	if message == "" {
		message = "codex stopped without an answer"
	}
	return fmt.Errorf("testing %s failed: %s", name, message)
}

// QuotaLine is the account's quota in one line.
func QuotaLine(st State, name string, now time.Time) string {
	return accountpool.QuotaLine(Spec, st, name, now)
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

// ProbeQuota probes an idle account's rate limits and reset credits.
func (s Store) ProbeQuota(ctx context.Context, name string) (bool, error) {
	return s.ProbeQuotaFor(ctx, name, Groups)
}

// ProbeQuotaFor probes an idle account when one of groups lacks a fresh reading.
func (s Store) ProbeQuotaFor(ctx context.Context, name string, groups []string) (bool, error) {
	now := s.now()
	var reserved time.Time
	var accountDir string
	err := s.Update(now, func(cfg *Config, st *State) ([]Event, error) {
		account, ok := cfg.Find(name)
		if !ok || !account.Enabled || !accountpool.ProbeDue(Spec, *st, name, groups, now) {
			return nil, nil
		}
		scan := time.Now()
		running, err := runningJobs()
		if err != nil {
			return nil, err
		}
		if time.Since(scan) > quotaLimits.Scan || len(running[name]) > 0 {
			return nil, nil
		}
		var claimed bool
		if *st, claimed = accountpool.ClaimProbe(Spec, *st, name, groups, s.now()); claimed {
			reserved = st.Accounts[name].QuotaProbing
			accountDir = s.base().AccountDirFor(*cfg, name)
		}
		return nil, nil
	})
	if err != nil || reserved.IsZero() {
		return false, err
	}
	end := reserved.Add(-quotaLimits.Stop)
	if limit := time.Now().Add(quotaLimits.Probe); limit.Before(end) {
		end = limit
	}
	if time.Until(end) <= 0 {
		return false, s.base().ReleaseProbe(name)
	}
	probeCtx, cancel := context.WithDeadline(ctx, end)
	defer cancel()
	probed, readErr := probeCodex(probeCtx, accountDir)
	now = s.now()
	err = s.Update(now, func(cfg *Config, st *State) ([]Event, error) {
		if !cfg.Has(name) {
			return nil, nil
		}
		*st = st.Clone()
		account := st.Account(name)
		account.QuotaProbing = time.Time{}
		st.Accounts[name] = account
		if probed.Email != "" {
			for i := range cfg.Accounts {
				if cfg.Accounts[i].Name == name && cfg.Accounts[i].Email == "" {
					cfg.Accounts[i].Email = probed.Email
				}
			}
		}
		if probed.Outcome.Kind == accountpool.KindSignIn {
			return recordProbe(st, name, probed.Outcome, now), nil
		}
		if probed.Readings != nil {
			*st = ApplyQuota(*st, name, *probed.Readings, QuotaFromProbe, now)
		}
		return nil, nil
	})
	if err == nil && readErr != nil && probed.Outcome.Kind != accountpool.KindSignIn {
		err = fmt.Errorf("read %s's usage: %w", name, readErr)
	}
	return true, err
}

// RefreshAfterJob reads an account's latest rate limits right after a job
// attempt ends and persists them under QuotaFromJob.
func (s Store) RefreshAfterJob(ctx context.Context, name string) *Readings {
	if ctx.Err() != nil {
		return nil
	}
	dir := s.AccountDir(name)
	probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	probed, err := probeCodex(probeCtx, dir)
	if err != nil || probed.Readings == nil {
		return nil
	}
	now := s.now()
	_ = s.Update(now, func(cfg *Config, st *State) ([]Event, error) {
		if !cfg.Has(name) {
			return nil, nil
		}
		*st = ApplyQuota(*st, name, *probed.Readings, QuotaFromJob, now)
		acc := st.Account(name)
		acc.QuotaAskedAt = now
		st.Accounts[name] = acc
		return nil, nil
	})
	return probed.Readings
}

// SetEnabled enables or disables an account.
func (s Store) SetEnabled(name string, enabled bool) (string, error) {
	_, _ = s.EnsureAdopted()
	return s.base().SetEnabled(name, enabled)
}

// SetPriority sets an account's priority.
func (s Store) SetPriority(name string, priority int) (string, error) {
	_, _ = s.EnsureAdopted()
	return s.base().SetPriority(name, priority)
}

// SetThresholds updates an account's per-window stop and reserve thresholds.
func (s Store) SetThresholds(name string, patch Thresholds) (string, error) {
	_, _ = s.EnsureAdopted()
	return s.base().SetThresholds(name, patch)
}

// Remove takes name out of the pool and deletes its pool-managed folder. If
// name pointed at an external home (such as an adopted ~/.codex), that folder
// is left untouched and externalHome is true.
func (s Store) Remove(name string) (externalHome bool, err error) {
	_, _ = s.EnsureAdopted()
	return s.base().Remove(name)
}

// Snapshot returns the pool's status at now (after ensuring any existing
// default sign-in is adopted).
func (s Store) Snapshot(now time.Time) (Status, error) {
	_, _ = s.EnsureAdopted()
	return s.base().Snapshot(now)
}

// JobPort connects a Codex job's attempts to Store.
type JobPort struct {
	Store    Store
	OnChoose func(account string) error
	Probe    func(ctx context.Context, account string, groups []string) (bool, error)
	Now      func() time.Time
}

func (p JobPort) base() accountpool.JobPort {
	return accountpool.JobPort{
		Store:    p.Store.base(),
		OnChoose: p.OnChoose,
		Probe:    p.Probe,
		Now:      p.Now,
	}
}

// Next chooses the account for a Codex attempt.
func (p JobPort) Next(ctx context.Context, ask accountpool.Ask) (accountpool.AccountTarget, *accountpool.Refusal, error) {
	return p.base().Next(ctx, ask)
}

// Record updates the pool from an attempt's outcome and refreshes live usage.
func (p JobPort) Record(ctx context.Context, account, model string, outcome accountpool.Outcome) error {
	// On a usage-limit stop that named no explicit reset time, refresh rate
	// limits first so we record Codex's exact reset timestamp when available.
	if outcome.Kind == accountpool.KindQuota && !outcome.ResetObserved() {
		if readings := p.Store.RefreshAfterJob(ctx, account); readings != nil {
			if gq, ok := readings.Groups[QuotaGroupCodex]; ok {
				var latest time.Time
				for _, w := range gq.Windows {
					if w.Fraction <= 0 && w.ResetAt.After(latest) {
						latest = w.ResetAt
					}
				}
				if !latest.IsZero() {
					outcome.ResetsAt = latest
					outcome.ResetFrom = accountpool.ResetFromDiagnostics
				}
			}
		}
	}
	err := p.base().Record(ctx, account, model, outcome)
	if outcome.Kind == accountpool.KindSuccess {
		p.Store.RefreshAfterJob(ctx, account)
	}
	return err
}

// FormatResetSummary returns a concise one-line summary of Codex reset credits
// and credit balance for `codex-pool status` text output.
func FormatResetSummary(opts *ResetOptions, now time.Time) []string {
	if opts == nil {
		return nil
	}
	var lines []string
	if opts.AvailableResets > 0 {
		var soonest time.Time
		for _, c := range opts.ResetCredits {
			if !c.ExpiresAt.IsZero() && (soonest.IsZero() || c.ExpiresAt.Before(soonest)) {
				soonest = c.ExpiresAt
			}
		}
		noun := "reset credit"
		if opts.AvailableResets != 1 {
			noun = "reset credits"
		}
		line := fmt.Sprintf("%d free usage %s on offer (claim on the accounts page)", opts.AvailableResets, noun)
		if !soonest.IsZero() {
			line += fmt.Sprintf("; earliest expires %s", soonest.Local().Format("2006-01-02 15:04"))
		}
		lines = append(lines, line)
	}
	if opts.Credits != nil && (opts.Credits.Unlimited || (opts.Credits.HasCredits && strings.TrimSpace(opts.Credits.Balance) != "")) {
		if opts.Credits.Unlimited {
			lines = append(lines, "Credits: unlimited")
		} else {
			lines = append(lines, fmt.Sprintf("Credits: %s available", trimBalance(opts.Credits.Balance)))
		}
	}
	return lines
}

func trimBalance(raw string) string {
	raw = strings.TrimSpace(raw)
	if dot := strings.IndexByte(raw, '.'); dot >= 0 && len(raw) > dot+3 {
		return raw[:dot+3]
	}
	return raw
}
