package agypool

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nklisch/peeragent/internal/accountpool"
	"github.com/nklisch/peeragent/internal/gemini"
)

// summaryPath is agy's language server's quota-summary call (Connect, JSON):
// the weekly and 5-hour limits per group the desktop app shows. Its body asks
// agy to refresh the summary first; without that agy can answer from hours
// before.
const (
	summaryPath = "/exa.language_server_pb.LanguageServerService/RetrieveUserQuotaSummary"
	summaryBody = `{"forceRefresh":true}`
)

// statusBodyLimit bounds the answer read: it is a few kilobytes.
const statusBodyLimit = 4 << 20

// QuotaReadable says this host can read quota from agy: Linux, where agy's
// ports are found in /proc. Elsewhere the pool learns quota only from its
// jobs' stops.
func QuotaReadable() bool { return runtime.GOOS == "linux" }

// ReadQuota asks the agy the pool started as process pid for its quota. agy's
// language server listens on two loopback ports, one plain HTTP and one HTTPS
// with a certificate it made itself; each is tried both ways. The call names
// no credential, and nothing but the quota fields is decoded from the answer.
// The whole read, every port and scheme, is bounded by ask; the readings are
// stamped with when it began.
func ReadQuota(ctx context.Context, pid int) (Readings, error) {
	began := time.Now().UTC()
	ctx, cancel := context.WithTimeout(ctx, quotaLimits.ask)
	defer cancel()
	ports, err := listeningPorts(pid)
	if err != nil {
		return Readings{}, err
	}
	if len(ports) == 0 {
		return Readings{}, errors.New("agy is not listening on any loopback port yet")
	}
	readings, err := readStatus(ctx, ports)
	readings.At = began
	return readings, err
}

// quotaRateLimitError preserves an explicit HTTP 429 from agy's quota endpoint
// so neither the port/scheme loop nor the startup retry loop sends more requests.
type quotaRateLimitError struct {
	delay time.Duration
}

func (e *quotaRateLimitError) Error() string {
	return "Antigravity asked to wait before reading usage again"
}

// readStatus asks each port, over HTTP and then HTTPS, until one answers with
// quota.
func readStatus(ctx context.Context, ports []int) (Readings, error) {
	last := errors.New("no port answered")
	for _, port := range ports {
		for _, scheme := range []string{"http", "https"} {
			readings, err := askStatus(ctx, scheme, port)
			if err == nil {
				return readings, nil
			}
			var rateErr *quotaRateLimitError
			if errors.Is(err, errNoQuota) || errors.As(err, &rateErr) || ctx.Err() != nil {
				return readings, err
			}
			last = err
		}
	}
	return Readings{}, last
}

// loopbackClient talks only to 127.0.0.1, takes no proxy from the
// environment, and accepts the certificate agy's language server made for
// itself: it is the pool's own child on this machine.
var loopbackClient = &http.Client{
	Transport: &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, _, err := net.SplitHostPort(addr)
			if err != nil || host != "127.0.0.1" {
				return nil, fmt.Errorf("refusing to dial %s: agy's language server is on 127.0.0.1", addr)
			}
			return (&net.Dialer{}).DialContext(ctx, network, addr)
		},
		TLSClientConfig:   &tls.Config{InsecureSkipVerify: true}, //nolint:gosec // loopback to agy's self-signed server
		DisableKeepAlives: true,
	},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func askStatus(ctx context.Context, scheme string, port int) (Readings, error) {
	ctx, cancel := context.WithTimeout(ctx, quotaLimits.ask)
	defer cancel()
	url := scheme + "://127.0.0.1:" + strconv.Itoa(port) + summaryPath
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader([]byte(summaryBody)))
	if err != nil {
		return Readings{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Connect-Protocol-Version", "1")
	resp, err := loopbackClient.Do(req)
	if err != nil {
		return Readings{}, fmt.Errorf("%s port %d: no answer", scheme, port)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusTooManyRequests {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		delay := accountpool.ParseRetryAfter(resp.Header.Get("Retry-After"), time.Now().UTC())
		if delay <= 0 {
			delay = accountpool.ParseWaitDelay(string(body))
		}
		return Readings{}, &quotaRateLimitError{delay: delay}
	}
	if resp.StatusCode != http.StatusOK {
		return Readings{}, fmt.Errorf("%s port %d: answered %d", scheme, port, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, statusBodyLimit))
	if err != nil {
		return Readings{}, fmt.Errorf("%s port %d: %w", scheme, port, err)
	}
	return ParseQuotaSummary(body)
}

// readWhenUp asks agy until its language server answers with quota, or ctx
// ends: a freshly started agy opens its ports and fetches its status a
// moment after its session opens.
func readWhenUp(ctx context.Context, pid int) (Readings, error) {
	for {
		readings, err := readAgyQuota(ctx, pid)
		var rateErr *quotaRateLimitError
		if err == nil || errors.As(err, &rateErr) {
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

// WatchQuota reads the account's quota from the agy a job's attempt runs on:
// at most once per jobEvery per account while it runs, across every job on
// the account, and once more as the attempt ends (unless it was cancelled).
// Ending the watch never waits on a read in flight: it is abandoned, so a
// cancel reaches agy's group as fast as without the watch; the read as an
// attempt ends gives way to the job's own cancellation. A read that fails
// changes nothing.
func (p JobPort) WatchQuota(ctx context.Context, account string, pid int) func(final bool) {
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
				p.readJob(watching, account, pid, false)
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
				p.readJob(ctx, account, pid, true)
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
func (p JobPort) readJob(ctx context.Context, account string, pid int, ending bool) {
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
	readings, err := readAgyQuota(ctx, pid)
	if err != nil || ctx.Err() != nil {
		return
	}
	_ = p.Store.keepReadings(account, readings, QuotaFromJob, p.now())
}

// ProbeQuota reads an idle account's quota: when no job runs on it, it is
// signed in, it has no reading that counts and it was not probed within
// probeEvery, a short-lived agy is started in its folder the way a job
// starts one, a session is opened without a prompt, its language server is
// asked once, and the agy is stopped with its process group. It reports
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
		scan := time.Now()
		running, err := runningJobs()
		if err != nil {
			return nil, err
		}
		if len(running[name]) > 0 {
			return nil, errors.New(jobMsg)
		}
		if time.Since(scan) > quotaLimits.scan {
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
// claim is one decision under pool.lock with the job index read in the same
// step, and it marks the account as probing: a job choosing it waits for the
// probe to end (JobPort.Next), so a probe's agy and a job's never run at once
// on one account.
func (s Store) probeQuota(ctx context.Context, name string, groups []string) (bool, error) {
	if !quotaReadable() {
		return false, nil
	}
	now := s.now()
	var res accountpool.Reservation
	err := s.Update(now, func(cfg *Config, st *State) ([]Event, error) {
		account, ok := cfg.Find(name)
		if !ok || !account.Enabled || !probeDue(*st, name, groups, now) {
			return nil, nil
		}
		scan := time.Now()
		running, err := runningJobs()
		if err != nil {
			return nil, err
		}
		if time.Since(scan) > quotaLimits.scan || len(running[name]) > 0 {
			return nil, nil
		}
		// The reservation starts now, after the lock wait and the index read.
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
	outcome := probeAgy(probeCtx, s.AccountDir(name), func(ctx context.Context, pid int) {
		sessionOpened = true
		up, cancel := context.WithTimeout(ctx, quotaLimits.up)
		defer cancel()
		readings, readErr = readWhenUp(up, pid)
	})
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
