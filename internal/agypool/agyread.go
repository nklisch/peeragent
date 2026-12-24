package agypool

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/nklisch/peeragent/internal/accountpool"
	"github.com/nklisch/peeragent/internal/gemini"
)

// QuotaReadable says this host can read quota from agy: everywhere, since
// the read is agy's own /usage command over ACP.
func QuotaReadable() bool { return true }

// quotaRateLimitError keeps a wait agy asked for on a usage read, so the
// startup retry loop sends no more reads.
type quotaRateLimitError struct {
	delay time.Duration
}

func (e *quotaRateLimitError) Error() string {
	return "Antigravity asked to wait before reading usage again"
}

// ReadQuota asks a running agy for its /usage report and reads the quota
// from it. The readings are stamped with when the read began.
func ReadQuota(ctx context.Context, read gemini.ReadUsage) (Readings, error) {
	if read == nil {
		return Readings{}, errors.New("no agy to read usage from")
	}
	began := time.Now().UTC()
	ctx, cancel := context.WithTimeout(ctx, quotaLimits.ask)
	defer cancel()
	usage, err := read(ctx)
	var wait *gemini.UsageWaitError
	if errors.As(err, &wait) {
		return Readings{}, &quotaRateLimitError{delay: wait.Delay}
	}
	if err != nil {
		return Readings{}, err
	}
	readings, err := ParseUsage(usage.Text, time.Local)
	readings.At = began
	if errors.Is(err, errUnreadable) {
		return readings, &unreadableError{version: usage.Version}
	}
	return readings, err
}

// unreadableError says agy's /usage answer no longer reads as the parser
// expects; the pool then learns the account's limits from its jobs' stops.
type unreadableError struct {
	version string
}

func (e *unreadableError) Error() string {
	return "agy's /usage answer could not be read"
}

// readWhenUp asks agy until its answer names a quota group, or ctx ends: a
// freshly opened session can answer before agy fetched its quota.
func readWhenUp(ctx context.Context, read gemini.ReadUsage) (Readings, error) {
	for {
		readings, err := readAgyQuota(ctx, read)
		if !errors.Is(err, errNoQuota) {
			return readings, err
		}
		select {
		case <-ctx.Done():
			return Readings{}, fmt.Errorf("agy's quota: %w (%v)", ctx.Err(), err)
		case <-time.After(300 * time.Millisecond):
		}
	}
}

// Seams for tests.
var (
	readAgyQuota = ReadQuota
	probeAgy     = gemini.ProbeWith
	runningJobs  = RunningJobs
)

// keepReadings records a reading, and logs once each model that fits no
// quota group.
func (s Store) keepReadings(name string, readings Readings, source string, now time.Time) error {
	var prior []Event
	if len(readings.Unknown) > 0 {
		prior, _ = s.Events()
	}
	return s.Update(now, func(cfg *Config, st *State) ([]Event, error) {
		if !cfg.Has(name) {
			return nil, nil
		}
		*st = ApplyQuota(*st, name, readings, source, now)
		return unknownModelEvents(prior, readings.Unknown, name, now), nil
	})
}

// noteUnreadable records, once per agy version, that agy's /usage answer
// did not read: the pool then learns limits from its jobs' stops, as on a host
// that reads no quota, until the parser follows agy's new form.
func (s Store) noteUnreadable(err error, account string, now time.Time) {
	var unreadable *unreadableError
	if !errors.As(err, &unreadable) {
		return
	}
	version := unreadable.version
	if version == "" {
		version = "(version not reported)"
	}
	text := fmt.Sprintf("agy %s answered /usage in a form peeragent cannot read; until peeragent reads it, the pool learns each account's limits from its jobs' quota stops", version)
	prior, _ := s.Events()
	for _, event := range prior {
		if event.Kind == EventUsageUnreadable && event.Text == text {
			return
		}
	}
	_ = s.Update(now, func(*Config, *State) ([]Event, error) {
		return []Event{{At: now, Kind: EventUsageUnreadable, Account: account, Text: text}}, nil
	})
}

// WatchQuota reads the account's quota from the agy a job's attempt runs on:
// at most once per jobEvery per account while it runs, across every job on
// the account, and once more as the attempt ends (unless it was cancelled).
// Ending the watch never waits on a read in flight: it is abandoned, so a
// cancel reaches agy's group as fast as without the watch; the read as an
// attempt ends gives way to the job's own cancellation. A read that fails
// changes nothing.
func (p JobPort) WatchQuota(ctx context.Context, account string, read gemini.ReadUsage) func(final bool) {
	if !QuotaReadable() {
		return func(bool) {}
	}
	watching, stop := context.WithCancel(ctx)
	every := quotaLimits.jobEvery
	go func() {
		ticker := time.NewTicker(every)
		defer ticker.Stop()
		for {
			select {
			case <-watching.Done():
				return
			case <-ticker.C:
				if watching.Err() != nil {
					return
				}
				p.readJob(watching, account, read, false)
			}
		}
	}()
	var once sync.Once
	return func(final bool) {
		once.Do(func() {
			stop()
			if !final || ctx.Err() != nil {
				return
			}
			finished := make(chan struct{})
			go func() {
				defer close(finished)
				p.readJob(ctx, account, read, true)
			}()
			select {
			case <-finished:
			case <-ctx.Done():
			}
		})
	}
}

// readJob asks a job's agy once. A read while the job runs takes its turn
// first; the read as an attempt ends always asks.
func (p JobPort) readJob(ctx context.Context, account string, read gemini.ReadUsage, ending bool) {
	now := p.now()
	claimed := ending
	err := p.Store.Update(now, func(cfg *Config, st *State) ([]Event, error) {
		if !cfg.Has(account) {
			claimed = false
			return nil, nil
		}
		if ending {
			*st = st.Clone()
			state := st.Account(account)
			state.QuotaAskedAt = now
			st.Accounts[account] = state
			return nil, nil
		}
		*st, claimed = claimJobRead(*st, account, now)
		return nil, nil
	})
	if err != nil || !claimed || ctx.Err() != nil {
		return
	}
	readings, err := readAgyQuota(ctx, read)
	if err != nil || ctx.Err() != nil {
		p.Store.noteUnreadable(err, account, p.now())
		return
	}
	_ = p.Store.keepReadings(account, readings, QuotaFromJob, p.now())
}

// ProbeQuota reads an idle account's quota: when no job runs on it, it is
// signed in, it has no reading that counts and it was not probed within
// probeEvery, a short-lived agy is started in its folder the way a job
// starts one, a session is opened, agy's /usage command is sent on it once
// (no model call), and the agy is stopped with its process group. It reports
// whether it probed. A sign-in the probe finds lapsed is recorded as a
// test's would be.
func (s Store) ProbeQuota(ctx context.Context, name string) (bool, error) {
	return s.ProbeQuotaFor(ctx, name, Groups)
}

// ProbeQuotaFor is ProbeQuota for a job that needs only groups read.
func (s Store) ProbeQuotaFor(ctx context.Context, name string, groups []string) (bool, error) {
	return s.probeQuota(ctx, name, groups)
}

func quotaReadable() bool {
	return Spec.QuotaReadable != nil && Spec.QuotaReadable()
}

// RefreshResult reports which quota groups an Antigravity refresh updated and
// which were unavailable in the provider's reply.
type RefreshResult struct {
	Updated []string
	Missing []string
}

// Message summarizes the refresh outcome for the page or CLI.
func (r RefreshResult) Message() string {
	if len(r.Missing) == 0 {
		return "Usage refreshed"
	}
	label := func(groups []string) string {
		names := make([]string, len(groups))
		for i, g := range groups {
			if g == gemini.QuotaGroupNonGoogle {
				names[i] = "Opus"
			} else {
				names[i] = groupShort(g)
			}
		}
		return strings.Join(names, ", ")
	}
	return fmt.Sprintf("Updated %s usage; %s usage unavailable", label(r.Updated), label(r.Missing))
}

func (s Store) reserveAccount(now time.Time, name string, lease time.Duration, jobMsg string, check func(account AccountState) error) (accountpool.Reservation, error) {
	var res accountpool.Reservation
	scan := accountpool.ScanRunning(runningJobs)
	err := s.Update(now, func(cfg *Config, st *State) ([]Event, error) {
		if !cfg.Has(name) {
			return nil, fmt.Errorf("the account pool has no account named %s; add it with `peeragent %s add`", name, Spec.CommandName)
		}
		account := st.Account(name)
		if check != nil {
			if err := check(account); err != nil {
				return nil, err
			}
		}
		if !account.Probing(now).IsZero() {
			return nil, fmt.Errorf("a usage read is already running for %s", name)
		}
		if scan.Err != nil {
			return nil, scan.Err
		}
		if len(scan.Running[name]) > 0 || scan.Missed(*st, name) {
			return nil, errors.New(jobMsg)
		}
		if scan.Took > quotaLimits.scan {
			return nil, fmt.Errorf("could not check running jobs for %s in time; try again", name)
		}
		*st, res = accountpool.ReserveProbe(*st, name, s.now().Add(lease))
		return nil, nil
	})
	return res, err
}

// Refresh reads an account's quota now, skipping only the idle probe interval.
// It refuses when quota cannot be read on this machine, when the account needs
// sign-in or verification, while the provider asked to wait, while another
// operation is running in the account folder, or while a job is running on the
// account (whose own watcher keeps the reading fresh). It records readings
// only and never spends quota.
func (s Store) Refresh(ctx context.Context, name string) (RefreshResult, error) {
	if !quotaReadable() {
		note := Spec.QuotaUnreadableNote
		if note == "" {
			note = "Antigravity usage cannot be read on this machine"
		}
		return RefreshResult{}, errors.New(note)
	}
	now := s.now()
	res, err := s.reserveAccount(now, name, quotaLimits.probing,
		fmt.Sprintf("a job is running on %s and keeps its usage reading fresh", name),
		func(account AccountState) error {
			if account.NeedsVerification != nil {
				return fmt.Errorf("Google wants %s verified; verify it and sign in again", name)
			}
			if !account.NeedsSignIn.IsZero() {
				return fmt.Errorf("%s needs sign-in", name)
			}
			if account.Cooling(now) {
				return accountpool.CoolingError(name, account.CooldownUntil, account.CooldownReason, now)
			}
			if account.UsageWaiting(now) {
				return &accountpool.UsageWaitError{Provider: "Antigravity", Account: name, Until: account.UsageRetryAt, Now: now}
			}
			return nil
		})
	if err != nil {
		return RefreshResult{}, err
	}
	pr, err := s.runProbe(ctx, name, res)
	if err != nil {
		return RefreshResult{}, err
	}
	if pr.outcome.Kind == gemini.KindSignIn || pr.outcome.Kind == gemini.KindVerification {
		return RefreshResult{}, ProbeError(name, pr.outcome)
	}
	var out RefreshResult
	for _, group := range Groups {
		if _, ok := pr.readings.Groups[group]; ok {
			out.Updated = append(out.Updated, group)
		} else {
			out.Missing = append(out.Missing, group)
		}
	}
	return out, nil
}

// probeQuota probes when one of groups lacks a reading that counts. The
// claim is one decision under pool.lock on a job index read just before it (a
// job that took the account since then stops it), and it marks the account as probing: a job choosing it waits for the
// probe to end (JobPort.Next), so a probe's agy and a job's never run at once
// on one account.
func (s Store) probeQuota(ctx context.Context, name string, groups []string) (bool, error) {
	if !quotaReadable() {
		return false, nil
	}
	now := s.now()
	if _, st, err := s.Load(); err != nil || !probeDue(st, name, groups, now) {
		return false, err
	}
	scan := accountpool.ScanRunning(runningJobs)
	if scan.Err != nil {
		return false, scan.Err
	}
	var res accountpool.Reservation
	err := s.Update(now, func(cfg *Config, st *State) ([]Event, error) {
		account, ok := cfg.Find(name)
		if !ok || !account.Enabled || !probeDue(*st, name, groups, now) {
			return nil, nil
		}
		if scan.Took > quotaLimits.scan || len(scan.Running[name]) > 0 || scan.Missed(*st, name) {
			return nil, nil
		}
		// The reservation starts now, after the index read and the lock wait.
		var claimed bool
		*st, res, claimed = claimProbe(*st, name, groups, s.now())
		if !claimed {
			res = accountpool.Reservation{}
		}
		return nil, nil
	})
	if err != nil || res.IsZero() {
		return false, err
	}
	_, err = s.runProbe(ctx, name, res)
	if errors.Is(err, errProbeExpired) {
		return false, nil
	}
	return true, err
}

var errProbeExpired = errors.New("probe reservation expired before starting")

type probeResult struct {
	outcome  gemini.Outcome
	readings Readings
}

func startupFailureError(name string, outcome gemini.Outcome) error {
	switch outcome.Cause {
	case gemini.CauseMissingCLI:
		return fmt.Errorf("read %s's quota: Antigravity CLI not found in PATH", name)
	case gemini.CauseStartFailed:
		return fmt.Errorf("read %s's quota: could not start Antigravity CLI", name)
	case gemini.CauseVersionTooOld:
		return fmt.Errorf("read %s's quota: %s", name, outcome.Message)
	case gemini.CauseStartupTimeout:
		return fmt.Errorf("read %s's quota: Antigravity timed out while starting", name)
	default:
		return fmt.Errorf("read %s's quota: Antigravity could not open a session", name)
	}
}

func (s Store) runProbe(ctx context.Context, name string, res accountpool.Reservation) (probeResult, error) {
	// The probe, its agy's stop included, ends inside its reservation: no
	// job takes the account while the probe's agy can still be alive.
	end := res.Until.Add(-quotaLimits.stop)
	if limit := time.Now().Add(quotaLimits.probe); limit.Before(end) {
		end = limit
	}
	if time.Until(end) <= 0 {
		if err := s.base().ReleaseReservation(res); err != nil {
			return probeResult{}, err
		}
		return probeResult{}, errProbeExpired
	}
	probeCtx, cancel := context.WithDeadline(ctx, end)
	defer cancel()
	var readings Readings
	var readErr error
	sessionOpened := false
	outcome := probeAgy(probeCtx, s.AccountDir(name), func(ctx context.Context, read gemini.ReadUsage) {
		sessionOpened = true
		up, cancel := context.WithTimeout(ctx, quotaLimits.up)
		defer cancel()
		readings, readErr = readWhenUp(up, read)
	})
	s.noteUnreadable(readErr, name, s.now())
	// agy is stopped: release our reservation if we still own it.
	if ctx.Err() != nil {
		if err := s.base().ReleaseReservation(res); err != nil {
			return probeResult{}, err
		}
		return probeResult{outcome: outcome}, ctx.Err()
	}
	var rateErr *quotaRateLimitError
	rateLimited := outcome.Kind == gemini.KindBusy || (sessionOpened && errors.As(readErr, &rateErr))
	var waitDelay time.Duration
	if rateErr != nil {
		waitDelay = rateErr.delay
	} else if outcome.Kind == gemini.KindBusy {
		waitDelay = outcome.RetryDelay
	}
	var prior []Event
	if sessionOpened && readErr == nil && len(readings.Unknown) > 0 {
		prior, _ = s.Events()
	}
	now := s.now()
	var waitUntil time.Time
	err := s.Update(now, func(cfg *Config, st *State) ([]Event, error) {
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
		if rateLimited {
			account, waitUntil = accountpool.RecordUsageWait(st.Account(name), waitDelay, now)
			st.Accounts[name] = account
			return nil, nil
		}
		if outcome.Kind == gemini.KindSignIn || outcome.Kind == gemini.KindVerification {
			if !owns {
				return nil, nil
			}
			return recordProbe(st, name, outcome, now), nil
		}
		if !sessionOpened || readErr != nil {
			return nil, nil
		}
		*st = ApplyQuota(*st, name, readings, QuotaFromProbe, now)
		account = st.Account(name)
		account.QuotaProbedAt = now
		st.Accounts[name] = account
		return unknownModelEvents(prior, readings.Unknown, name, now), nil
	})
	pr := probeResult{outcome: outcome, readings: readings}
	if err != nil {
		return pr, err
	}
	if rateLimited {
		return pr, &accountpool.UsageWaitError{Provider: "Antigravity", Account: name, Until: waitUntil, Now: now}
	}
	if outcome.Kind == gemini.KindSignIn || outcome.Kind == gemini.KindVerification {
		return pr, nil
	}
	if !sessionOpened {
		return pr, startupFailureError(name, outcome)
	}
	if readErr != nil {
		return pr, fmt.Errorf("read %s's quota: %w", name, readErr)
	}
	return pr, nil
}
