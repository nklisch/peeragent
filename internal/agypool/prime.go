package agypool

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/nklisch/peeragent/internal/executil"
	"github.com/nklisch/peeragent/internal/gemini"
	"github.com/nklisch/peeragent/internal/result"
)

// PrimePrompt is the tiny prompt a priming job sends to start an account's
// weekly quota window at its stagger slot.
const PrimePrompt = "Reply with OK."

// primeLimits bound priming retries and leases. Tests may shorten retryDelay.
var primeLimits = struct {
	// maxFailures is the total failed attempts for one slot before priming
	// stops and shows the failure on the page (initial attempt + 1 retry).
	maxFailures int
	// retryDelay is how long priming waits before its single retry.
	retryDelay time.Duration
	// timeout bounds one priming job.
	timeout time.Duration
	// inFlight is the lease while a priming job runs; slightly longer than
	// timeout so a crashed process's lease lapses cleanly.
	inFlight time.Duration
}{
	maxFailures: 2,
	retryDelay:  time.Minute,
	timeout:     3 * time.Minute,
	inFlight:    4 * time.Minute,
}

// PrimeRecord tracks priming execution for one account and quota group so a
// slot is primed at most once a week, a failed prime is retried at most once
// and shown on the page, and a serve restart never loops.
type PrimeRecord struct {
	PrimedAt      time.Time `json:"primed_at,omitzero"`
	InFlightUntil time.Time `json:"in_flight_until,omitzero"`
	FailedAt      time.Time `json:"failed_at,omitzero"`
	Failures      int       `json:"failures,omitempty"`
	Error         string    `json:"error,omitempty"`
}

func (p *PrimeRecord) clone() *PrimeRecord {
	if p == nil {
		return nil
	}
	cp := *p
	return &cp
}

func (p *PrimeRecord) empty() bool {
	return p == nil || (p.PrimedAt.IsZero() && p.InFlightUntil.IsZero() && p.FailedAt.IsZero() && p.Failures == 0 && p.Error == "")
}

func (p *PrimeRecord) inFlight(now time.Time) bool {
	return p != nil && now.Before(p.InFlightUntil)
}

func (p *PrimeRecord) exhausted(now time.Time) bool {
	return p != nil && p.Failures >= primeLimits.maxFailures && !p.FailedAt.IsZero() && now.Sub(p.FailedAt) < WeekLength
}

// PrimeModel is the model alias peeragent uses to prime a quota group.
func PrimeModel(group string) string {
	if group == gemini.QuotaGroupNonGoogle {
		return "opus"
	}
	return "neon"
}

// PrimeDue reports whether account name should be primed for group at now:
// enabled, automatic, signed in, not cooling or held, no probe in flight, no
// weekly window already running (five-hour windows are never primed), its
// stagger slot has arrived, no priming job is in flight for the group, and it
// has not exhausted its single retry.
func PrimeDue(cfg Config, st State, name, group string, now time.Time) bool {
	if !QuotaReadable() {
		return false
	}
	account, ok := cfg.find(name)
	if !ok || !account.Enabled || !account.Automatic {
		return false
	}
	// Serialize priming within a quota group so two unstarted accounts cannot
	// start their weeks in lockstep.
	for _, other := range cfg.Accounts {
		if other.Enabled && other.Automatic {
			if p := st.account(other.Name).Groups[group].Prime; p.inFlight(now) {
				return false
			}
		}
	}
	state := st.account(name)
	if !state.available(group, now) || !state.probing(now).IsZero() {
		return false
	}
	if _, _, running := state.weeklyStart(group, now); running {
		return false
	}
	if p := state.Groups[group].Prime; p != nil {
		if p.exhausted(now) {
			return false
		}
		if p.Failures > 0 && !p.FailedAt.IsZero() && now.Before(p.FailedAt.Add(primeLimits.retryDelay)) {
			return false
		}
	}
	return slotHoldUntil(cfg, st, group, name, now).IsZero()
}

// NextPrimeCandidate returns the first account in group's slot plan that is
// due to be primed at now.
func NextPrimeCandidate(cfg Config, st State, group string, now time.Time) (string, bool) {
	if !QuotaReadable() {
		return "", false
	}
	plan := PlanGroup(cfg, st, group, now)
	for _, slot := range plan.Slots {
		if PrimeDue(cfg, st, slot.Account, group, now) {
			return slot.Account, true
		}
	}
	return "", false
}

// PrimeNext checks group for an account due to be primed and, when one is
// found and no job is running on that account and group, primes it once.
// If probeFn is non-nil and the account lacks a fresh reading of group, it
// probes first to confirm the weekly window has not already started and to
// capture the before-prime reading in the history.
func (s Store) PrimeNext(
	ctx context.Context,
	group string,
	nowFn func() time.Time,
	probeFn func(ctx context.Context, account string, groups []string) (bool, error),
	runFn func(ctx context.Context, account, group string) error,
) (account string, ran bool, err error) {
	if !QuotaReadable() || runFn == nil {
		return "", false, nil
	}
	clock := nowFn
	if clock == nil {
		clock = s.now
	}
	cfg, st, err := s.Load()
	if err != nil {
		return "", false, err
	}
	now := clock().UTC()
	name, ok := NextPrimeCandidate(cfg, st, group, now)
	if !ok {
		return "", false, nil
	}
	// Capture a fresh reading before priming when none counts, confirming the
	// week is still unstarted and recording the pre-prime quota fraction.
	if probeFn != nil && st.account(name).lacksReading([]string{group}, now) {
		if _, probeErr := probeFn(ctx, name, []string{group}); probeErr != nil {
			return "", false, probeErr
		}
		if ctx.Err() != nil {
			return "", false, ctx.Err()
		}
	}

	var startedAt time.Time
	claimed := false
	now = clock().UTC()
	err = s.Update(now, func(cfg *Config, st *State) ([]Event, error) {
		if !PrimeDue(*cfg, *st, name, group, now) {
			return nil, nil
		}
		scan := time.Now()
		running, err := runningJobs()
		if err != nil {
			return nil, err
		}
		if time.Since(scan) > quotaLimits.scan || hasRunningGroupJob(running[name], group) {
			return nil, nil
		}
		*st = st.clone()
		acc := st.account(name)
		gs := acc.Groups[group]
		p := gs.Prime.clone()
		if p == nil {
			p = &PrimeRecord{}
		}
		startedAt = clock().UTC()
		p.InFlightUntil = startedAt.Add(primeLimits.inFlight)
		gs.Prime = p
		acc.Groups[group] = gs
		st.Accounts[name] = acc
		claimed = true
		return nil, nil
	})
	if err != nil || !claimed {
		return "", false, err
	}

	primeCtx, cancel := context.WithTimeout(ctx, primeLimits.timeout)
	defer cancel()
	runErr := runFn(primeCtx, name, group)

	finishNow := clock().UTC()
	updateErr := s.Update(finishNow, func(cfg *Config, st *State) ([]Event, error) {
		if !cfg.Has(name) {
			return nil, nil
		}
		*st = st.clone()
		acc := st.account(name)
		gs := acc.Groups[group]
		p := gs.Prime.clone()
		if p == nil {
			p = &PrimeRecord{}
		}
		p.InFlightUntil = time.Time{}
		var events []Event
		switch {
		case runErr == nil:
			p.PrimedAt = startedAt
			p.Failures = 0
			p.FailedAt = time.Time{}
			p.Error = ""
			events = append(events, Event{
				At:      finishNow,
				Kind:    EventPrimed,
				Account: name,
				Group:   group,
				Model:   PrimeModel(group),
			})
		case ctx.Err() != nil && errors.Is(runErr, ctx.Err()):
			// Server shutting down: release in-flight without counting a failure.
		default:
			p.Failures++
			p.FailedAt = finishNow
			p.Error = runErr.Error()
			events = append(events, Event{
				At:      finishNow,
				Kind:    EventPrimeFailed,
				Account: name,
				Group:   group,
				Model:   PrimeModel(group),
				Text:    p.Error,
			})
		}
		if p.empty() {
			gs.Prime = nil
		} else {
			gs.Prime = p
		}
		acc.Groups[group] = gs
		st.Accounts[name] = acc
		return events, nil
	})
	if runErr != nil {
		return name, true, runErr
	}
	return name, true, updateErr
}

// hasRunningGroupJob reports whether any running job on an account belongs to
// group (or has an unknown group, to stay conservative).
func hasRunningGroupJob(jobs []RunningJob, group string) bool {
	for _, job := range jobs {
		if job.Group == "" || job.Group == group {
			return true
		}
	}
	return false
}

// RunPrimeJob runs one priming job as an ordinary pinned peeragent CLI call
// (`--account NAME --model MODEL --effort low --no-preamble --sandbox`) in a
// private directory under the pool root, stopped cleanly by its owned process
// group handle if ctx ends.
func (s Store) RunPrimeJob(ctx context.Context, exe, account, group string) error {
	if exe == "" {
		var err error
		exe, err = os.Executable()
		if err != nil {
			return fmt.Errorf("find peeragent binary: %w", err)
		}
	}
	primeDir := filepath.Join(s.Root, "prime")
	if err := os.MkdirAll(primeDir, 0o700); err != nil {
		return fmt.Errorf("prepare priming folder: %w", err)
	}
	args := []string{
		"--agent", "gemini",
		"--account", account,
		"--model", PrimeModel(group),
		"--effort", "low",
		"--no-preamble",
		"--sandbox",
		"--cwd", primeDir,
		"--json",
		"--", PrimePrompt,
	}
	cmd := exec.Command(exe, args...)
	cmd.Dir = primeDir
	cmd.Env = primeEnv(os.Environ(), s.Root)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	owned, err := executil.StartOwned(cmd)
	if err != nil {
		return fmt.Errorf("start priming job: %w", err)
	}
	select {
	case <-owned.Exited():
	case <-ctx.Done():
		_ = owned.Stop()
	}
	reapErr := owned.Reap()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var res result.Result
	if json.Unmarshal(bytes.TrimSpace(stdout.Bytes()), &res) == nil && res.Status != "" {
		if res.Status == result.StatusSuccess && reapErr == nil {
			return nil
		}
		if msg := strings.TrimSpace(res.Summary); msg != "" {
			return errors.New(msg)
		}
		return fmt.Errorf("priming job ended with status %s", res.Status)
	}
	if reapErr != nil {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return fmt.Errorf("%v: %s", reapErr, firstLine(msg))
		}
		return reapErr
	}
	return nil
}

func primeEnv(env []string, root string) []string {
	drop := []string{
		RootEnv + "=",
		"PEERAGENT_JOB_ID=",
		"PEERAGENT_JOB_DIR=",
		"PEERAGENT_MAILBOX_DIR=",
	}
	out := make([]string, 0, len(env)+1)
	for _, entry := range env {
		skip := false
		for _, prefix := range drop {
			if strings.HasPrefix(entry, prefix) {
				skip = true
				break
			}
		}
		if !skip {
			out = append(out, entry)
		}
	}
	return append(out, RootEnv+"="+root)
}

func firstLine(text string) string {
	line, _, _ := strings.Cut(text, "\n")
	if len(line) > 200 {
		return line[:200]
	}
	return line
}
