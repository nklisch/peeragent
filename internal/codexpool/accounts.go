package codexpool

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/nklisch/peeragent/internal/accountpool"
	"github.com/nklisch/peeragent/internal/executil"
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
	res, dir, err := s.reserveUsage(name, quotaLimits.Probing, nil)
	if err != nil {
		return result, err
	}
	stopRenew, currentRes := s.base().StartReservationHeartbeat(res, quotaLimits.Probing)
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
	stopRenew()
	finalRes := currentRes()
	now := s.now()
	err = s.Update(now, func(cfg *Config, st *State) ([]Event, error) {
		*st = st.Clone()
		if probed.Email != "" {
			if prior, ok := cfg.WithEmail(probed.Email); ok && prior.Name != name {
				result.Twin = prior.Name
			}
		}
		for i := range cfg.Accounts {
			if cfg.Accounts[i].Name == name && probed.Email != "" {
				if cfg.Accounts[i].Email != probed.Email {
					cfg.Accounts[i].PlannedResets = nil
					cfg.Accounts[i].ScheduledResets = nil
				}
				cfg.Accounts[i].Email = probed.Email
			}
		}
		account := st.Account(name)
		if account.OwnsProbe(finalRes) {
			account.QuotaProbing, account.QuotaProbingOwner = time.Time{}, ""
			st.Accounts[name] = account
		}
		*st = SignedIn(*st, name)
		events := []Event{{At: now, Kind: EventSignedIn, Account: name}}
		return append(events, recordTest(st, name, probed.Outcome, probed.Readings, now)...), nil
	})
	if err == nil {
		released = true
	}
	return result, err
}

// Test probes an account's sign-in and rate limits without spending quota.
func (s Store) Test(ctx context.Context, name string) (Outcome, error) {
	_, _ = s.EnsureAdopted()
	res, dir, err := s.reserveUsage(name, quotaLimits.Probing, nil)
	if err != nil {
		return Outcome{}, err
	}
	released := false
	defer func() {
		if !released {
			_ = s.base().ReleaseReservation(res)
		}
	}()
	probeCtx, cancel := context.WithTimeout(ctx, quotaLimits.Probe)
	defer cancel()
	probed, _ := probeCodex(probeCtx, dir)
	if ctx.Err() != nil || probed.Outcome.Kind == accountpool.KindInterrupted {
		if err := s.base().ReleaseReservation(res); err != nil {
			return Outcome{}, err
		}
		released = true
		if ctx.Err() != nil {
			return Outcome{Kind: accountpool.KindInterrupted, Message: ctx.Err().Error()}, ctx.Err()
		}
		return probed.Outcome, errors.New(probed.Outcome.Message)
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
		if probed.Email != "" {
			for i := range cfg.Accounts {
				if cfg.Accounts[i].Name == name && cfg.Accounts[i].Email == "" {
					cfg.Accounts[i].Email = probed.Email
				}
			}
		}
		if probed.Outcome.Kind == accountpool.KindSignIn && !owns {
			return nil, nil
		}
		return recordTest(st, name, probed.Outcome, probed.Readings, now), nil
	})
	if err == nil {
		released = true
	}
	return probed.Outcome, err
}

// errUsageBusy is returned when another reader already holds the account's
// per-account reservation.
var errUsageBusy = errors.New("usage read already running")

func (s Store) reserveUsage(name string, lease time.Duration, check func(cfg *Config, st *State, now time.Time) error) (accountpool.Reservation, string, error) {
	var res accountpool.Reservation
	var dir string
	now := s.now()
	err := s.Update(now, func(cfg *Config, st *State) ([]Event, error) {
		if !cfg.Has(name) {
			return nil, fmt.Errorf("the account pool has no account named %s; add it with `peeragent %s add`", name, Spec.CommandName)
		}
		if check != nil {
			if err := check(cfg, st, now); err != nil {
				return nil, err
			}
		}
		state := st.Account(name)
		if !state.Probing(now).IsZero() {
			return nil, fmt.Errorf("%w for %s", errUsageBusy, name)
		}
		*st, res = accountpool.ReserveProbe(*st, name, s.now().Add(lease))
		dir = s.base().AccountDirFor(*cfg, name)
		return nil, nil
	})
	return res, dir, err
}

// Refresh reads usage now without claiming or scheduling any reset.
// Both the page Refresh button and `peeragent codex-pool refresh` use it.
// It refuses when sign-in has lapsed, while the provider asked to wait, or
// while another usage read or renewal is already running on the account.
func (s Store) Refresh(ctx context.Context, name string) error {
	_, _ = s.EnsureAdopted()
	res, dir, err := s.reserveUsage(name, quotaLimits.Probing, func(_ *Config, st *State, now time.Time) error {
		state := st.Account(name)
		if state.SignInBlocked() {
			return fmt.Errorf("%s needs sign-in", name)
		}
		if state.Cooling(now) {
			return accountpool.CoolingError(name, state.CooldownUntil, state.CooldownReason, now)
		}
		if state.UsageWaiting(now) {
			return &accountpool.UsageWaitError{Provider: "Codex", Account: name, Until: state.UsageRetryAt, Now: now}
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, errUsageBusy) {
			return fmt.Errorf("a usage read is already running for %s", name)
		}
		return err
	}
	readCtx, cancel := context.WithTimeout(ctx, quotaLimits.Probe)
	defer cancel()
	_, err = s.readUsage(readCtx, name, dir, QuotaFromProbe, res)
	return err
}

// RefreshAndApplyPlan reads usage now and applies any eligible planned reset
// credit. Only automatic idle paths call it; manual commands use Refresh.
func (s Store) RefreshAndApplyPlan(ctx context.Context, name string) error {
	if err := s.Refresh(ctx, name); err != nil {
		return err
	}
	return s.usePlan(ctx, name, accountpool.Ask{})
}

// refreshOrReuse serializes worker usage reads across processes: if another
// reader is already in flight on name, it waits and reuses the fresh reading
// produced during the wait instead of launching a second app-server.
func (s Store) refreshOrReuse(ctx context.Context, name, source string) (*Readings, error) {
	waitBegan := s.now()
	waited := false
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var res accountpool.Reservation
		var dir string
		var probing time.Time
		var reused *Readings
		now := s.now()
		err := s.Update(now, func(cfg *Config, st *State) ([]Event, error) {
			if !cfg.Has(name) {
				return nil, fmt.Errorf("the account pool has no account named %s; add it with `peeragent %s add`", name, Spec.CommandName)
			}
			state := st.Account(name)
			if probing = state.Probing(now); !probing.IsZero() {
				return nil, nil
			}
			g := state.Groups[QuotaGroupCodex]
			fresh := g.Quota != nil && state.UsageFailedAt.IsZero() && len(g.Quota.Windows) > 0 &&
				(!g.Quota.ReadAt.Before(waitBegan) || (waited && (!state.QuotaProbedAt.Before(waitBegan) || !state.QuotaAskedAt.Before(waitBegan))))
			if fresh {
				reused = &Readings{
					Groups:       map[string]GroupQuota{QuotaGroupCodex: {Windows: slices.Clone(g.Quota.Windows)}},
					ResetOptions: state.ResetOptions.Clone(),
					At:           g.Quota.ReadAt,
				}
				return nil, nil
			}
			*st, res = accountpool.ReserveProbe(*st, name, s.now().Add(quotaLimits.Probing))
			dir = s.base().AccountDirFor(*cfg, name)
			return nil, nil
		})
		if err != nil {
			return nil, err
		}
		if reused != nil {
			return reused, nil
		}
		if !probing.IsZero() {
			waited = true
			delay := min(100*time.Millisecond, max(time.Until(probing), time.Millisecond))
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil, ctx.Err()
			case <-timer.C:
			}
			continue
		}
		readCtx, cancel := context.WithTimeout(ctx, quotaLimits.Probe)
		defer cancel()
		return s.readUsage(readCtx, name, dir, source, res)
	}
}

func (s Store) refreshOnly(ctx context.Context, name string) error {
	_, err := s.refreshOrReuse(ctx, name, QuotaFromProbe)
	return err
}

// Keep a failed attempt distinct from an old successful reading while
// preserving the last valid quota restriction (with its original freshness and
// reset deadlines) so routing never treats a spent account as ready.
func recordUsage(st *State, name string, r *Readings, source string, began, now time.Time) {
	*st = st.Clone()
	a := st.Account(name)
	g := a.Groups[QuotaGroupCodex]
	if g.NewestRead.After(began) {
		return
	}
	if r == nil {
		a.UsageFailedAt, a.ResetOptions = now, nil
		st.Accounts[name] = a
		return
	}
	// A lagging usage endpoint can still report room immediately after an
	// explicit stop. Only a refill can override that stop.
	refilled := false
	for _, w := range r.Groups[QuotaGroupCodex].Windows {
		if g.Quota == nil {
			refilled = refilled || w.Fraction == 1
			continue
		}
		for _, old := range g.Quota.Windows {
			if old.Window == w.Window && w.Fraction > old.Fraction {
				refilled = true
			}
		}
	}
	a.UsageFailedAt = time.Time{}
	a.ResetOptions = nil
	st.Accounts[name] = a
	*st = ApplyQuota(*st, name, *r, source, now)
	a = st.Account(name)
	// A fresh provider reading with room supersedes a previous usage stop.
	if refilled && a.DryUntil(Spec, QuotaGroupCodex, now).IsZero() {
		g = a.Groups[QuotaGroupCodex]
		g.HeldUntil, g.Stop, g.Model = time.Time{}, "", ""
		a.Groups[QuotaGroupCodex] = g
	}
	st.Accounts[name] = a
}

func recordTest(st *State, name string, outcome Outcome, readings *Readings, now time.Time) []Event {
	*st = st.Clone()
	events := recordProbe(st, name, outcome, now)
	recordUsage(st, name, readings, QuotaFromProbe, now, now)
	if readings != nil {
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

// ProbeQuota serves page polls. The app-server can read alongside a job.
// Recheck the interval, cooldown, and usage backoff under the store lock
// while taking the per-account reservation, then apply any eligible planned
// reset credit after a successful read.
func (s Store) ProbeQuota(ctx context.Context, name string) (bool, error) {
	var res accountpool.Reservation
	var dir string
	now := s.now()
	err := s.Update(now, func(cfg *Config, st *State) ([]Event, error) {
		a, ok := cfg.Find(name)
		state := st.Account(name)
		if !ok || !a.Enabled || state.SignInBlocked() || state.Cooling(now) || state.UsageWaiting(now) || !state.Probing(now).IsZero() {
			return nil, nil
		}
		last := state.QuotaProbedAt
		if newest := state.Groups[QuotaGroupCodex].NewestRead; newest.After(last) {
			last = newest
		}
		if state.UsageFailedAt.After(last) {
			last = state.UsageFailedAt
		}
		if !PageReadDue(last, state.ResetOptions, state.HeldFor(Spec, a, QuotaGroupCodex, now, true), !state.UsageFailedAt.IsZero(), now) {
			return nil, nil
		}
		*st, res = accountpool.ReserveProbe(*st, name, s.now().Add(quotaLimits.Probing))
		dir = s.base().AccountDirFor(*cfg, name)
		return nil, nil
	})
	if err != nil || res.IsZero() {
		return false, err
	}
	readCtx, cancel := context.WithTimeout(ctx, quotaLimits.Probe)
	defer cancel()
	if _, err := s.readUsage(readCtx, name, dir, QuotaFromProbe, res); err != nil {
		return true, err
	}
	return true, s.usePlan(ctx, name, accountpool.Ask{})
}

func PageReadDue(last time.Time, offers *ResetOptions, spent, failed bool, now time.Time) bool {
	interval := time.Minute
	if spent || failed || offers != nil && offers.AvailableResets > 0 {
		interval = 5 * time.Second
	}
	return now.Sub(last) >= interval
}

// ProbeQuotaFor probes an idle account when one of groups lacks a fresh reading.
func (s Store) ProbeQuotaFor(ctx context.Context, name string, groups []string) (bool, error) {
	now := s.now()
	var res accountpool.Reservation
	var accountDir string
	if _, st, err := s.Load(); err != nil || !accountpool.ProbeDue(Spec, st, name, groups, now) {
		return false, err
	}
	scan := accountpool.ScanRunning(runningJobs)
	if scan.Err != nil {
		return false, scan.Err
	}
	err := s.Update(now, func(cfg *Config, st *State) ([]Event, error) {
		account, ok := cfg.Find(name)
		if !ok || !account.Enabled || !accountpool.ProbeDue(Spec, *st, name, groups, now) {
			return nil, nil
		}
		if scan.Took > quotaLimits.Scan || len(scan.Running[name]) > 0 || scan.Missed(*st, name) {
			return nil, nil
		}
		var claimed bool
		if *st, res, claimed = accountpool.ClaimProbe(Spec, *st, name, groups, s.now()); claimed {
			accountDir = s.base().AccountDirFor(*cfg, name)
		}
		return nil, nil
	})
	if err != nil || res.IsZero() {
		return false, err
	}
	end := res.Until.Add(-quotaLimits.Stop)
	if limit := time.Now().Add(quotaLimits.Probe); limit.Before(end) {
		end = limit
	}
	if time.Until(end) <= 0 {
		return false, s.base().ReleaseReservation(res)
	}
	probeCtx, cancel := context.WithDeadline(ctx, end)
	defer cancel()
	_, err = s.readUsage(probeCtx, name, accountDir, QuotaFromProbe, res)
	return true, err
}

func (s Store) readUsage(ctx context.Context, name, dir, source string, res accountpool.Reservation) (*Readings, error) {
	began := s.now()
	probed, _ := probeCodex(ctx, dir)
	if ctx.Err() != nil || probed.Outcome.Kind == accountpool.KindInterrupted {
		if err := s.base().ReleaseReservation(res); err != nil {
			return nil, err
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.New(probed.Outcome.Message)
	}
	now := s.now()
	var waitUntil time.Time
	err := s.Update(now, func(cfg *Config, st *State) ([]Event, error) {
		if !cfg.Has(name) {
			return nil, nil
		}
		*st = st.Clone()
		a := st.Account(name)
		owns := res.IsZero() || a.OwnsProbe(res)
		if !res.IsZero() && a.OwnsProbe(res) {
			a.QuotaProbing, a.QuotaProbingOwner = time.Time{}, ""
			st.Accounts[name] = a
		}
		if a.Groups[QuotaGroupCodex].NewestRead.After(began) {
			return nil, nil
		}
		if probed.Readings != nil {
			if source == QuotaFromJob {
				a.QuotaAskedAt = now
			} else {
				a.QuotaProbedAt = now
			}
			st.Accounts[name] = a
		}
		if probed.Outcome.Kind == accountpool.KindBusy {
			a, waitUntil = accountpool.RecordUsageWait(st.Account(name), probed.Outcome.RetryDelay, now)
			st.Accounts[name] = a
		}
		recordUsage(st, name, probed.Readings, source, began, now)
		if probed.Outcome.Kind == accountpool.KindSignIn {
			if !owns {
				return nil, nil
			}
			return recordProbe(st, name, probed.Outcome, now), nil
		}
		if probed.Readings != nil {
			if a.SignInBlocked() {
				*st = SignedIn(*st, name)
			}
			for i := range cfg.Accounts {
				acc := &cfg.Accounts[i]
				if acc.Name != name {
					continue
				}
				if probed.Email != "" {
					if acc.Email != "" && acc.Email != probed.Email {
						acc.PlannedResets = nil
						acc.ScheduledResets = nil
					}
					acc.Email = probed.Email
				}
				for id := range acc.PlannedResets {
					if _, scheduled := acc.ScheduledResets[id]; !scheduled && !slices.ContainsFunc(st.Account(name).AvailableCredits(now), func(c ResetCredit) bool { return c.ID == id }) {
						delete(acc.PlannedResets, id)
					}
				}
			}
		}
		return nil, nil
	})
	if err != nil {
		return nil, err
	}
	if probed.Readings == nil {
		if probed.Outcome.Kind == accountpool.KindSignIn {
			return nil, ProbeError(name, probed.Outcome)
		}
		if probed.Outcome.Kind == accountpool.KindBusy {
			return nil, &accountpool.UsageWaitError{Provider: "Codex", Account: name, Until: waitUntil, Now: now}
		}
		return nil, fmt.Errorf("usage read failed for %s", name)
	}
	return probed.Readings, nil
}

func (s Store) RefreshAfterJob(ctx context.Context, name string) *Readings {
	if ctx.Err() != nil {
		return nil
	}
	probeCtx, cancel := context.WithTimeout(ctx, quotaLimits.Probe)
	defer cancel()
	readings, _ := s.refreshOrReuse(probeCtx, name, QuotaFromJob)
	return readings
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

// SetThresholds updates an account's per-window usage limits.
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
	status, err := s.base().Snapshot(now)
	if err != nil {
		return status, err
	}
	events, err := s.base().RecentEvents(100)
	for _, e := range events {
		if e.Kind == EventReset {
			status.ResetEvents = append(status.ResetEvents, e)
		}
	}
	return status, err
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
	port := p.base()
	port.BeforeChoice = p.Store.beforeChoice
	return port.Next(ctx, ask)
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
	if err == nil && outcome.Kind == accountpool.KindSuccess {
		if p.Store.RefreshAfterJob(ctx, account) != nil {
			return p.Store.usePlan(ctx, account, accountpool.Ask{Model: model, Job: executil.JobID(ctx)})
		}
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
