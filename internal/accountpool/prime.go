package accountpool

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/nklisch/peeragent/internal/executil"
	"github.com/nklisch/peeragent/internal/result"
	"github.com/nklisch/peeragent/internal/termtext"
)

// PrimePrompt is the tiny prompt a priming job sends to start an account's
// weekly quota window at its stagger slot.
const PrimePrompt = "Reply with OK."

// PrimeRecord tracks priming execution for one account and quota group.
type PrimeRecord struct {
	PrimedAt      time.Time `json:"primed_at,omitzero"`
	InFlightUntil time.Time `json:"in_flight_until,omitzero"`
	FailedAt      time.Time `json:"failed_at,omitzero"`
	Failures      int       `json:"failures,omitempty"`
	Error         string    `json:"error,omitempty"`
}

// Clone returns a copy of p.
func (p *PrimeRecord) Clone() *PrimeRecord {
	if p == nil {
		return nil
	}
	cp := *p
	return &cp
}

// Empty reports whether p has no fields set.
func (p *PrimeRecord) Empty() bool {
	return p == nil || (p.PrimedAt.IsZero() && p.InFlightUntil.IsZero() && p.FailedAt.IsZero() && p.Failures == 0 && p.Error == "")
}

// InFlight reports whether a priming job lease is active at now.
func (p *PrimeRecord) InFlight(now time.Time) bool {
	return p != nil && now.Before(p.InFlightUntil)
}

// FailureActive reports whether a previous priming failure still belongs to
// the account's current slot.
func (p *PrimeRecord) FailureActive(spec *Spec, cfg Config, st State, name, group string, now time.Time) bool {
	if p == nil || p.Failures == 0 || p.FailedAt.IsZero() || now.Sub(p.FailedAt) >= WeekLength {
		return false
	}
	for _, other := range EnabledAutomatic(cfg) {
		if other.Name == name {
			continue
		}
		if start, _, running := st.Account(other.Name).WeeklyStart(spec, group, now); running && start.After(p.FailedAt) {
			return false
		}
	}
	return true
}

// ExhaustedFor reports whether priming has exhausted retries for this slot.
func (p *PrimeRecord) ExhaustedFor(spec *Spec, cfg Config, st State, name, group string, now time.Time) bool {
	maxAttempts := len(spec.pLimits().RetryDelays) + 1
	return p.FailureActive(spec, cfg, st, name, group, now) && p.Failures >= maxAttempts
}

// NextRetry returns the upcoming retry number and time when waiting to retry.
func (p *PrimeRecord) NextRetry(spec *Spec, cfg Config, st State, name, group string, now time.Time) (retry int, at time.Time, ok bool) {
	delays := spec.pLimits().RetryDelays
	maxAttempts := len(delays) + 1
	if !p.FailureActive(spec, cfg, st, name, group, now) || p.Failures >= maxAttempts {
		return 0, time.Time{}, false
	}
	delay := delays[p.Failures-1]
	return p.Failures, p.FailedAt.Add(delay).UTC(), true
}

func unprobedOtherFailure(spec *Spec, cfg Config, st State, name, group string, now time.Time) (string, time.Time, bool) {
	for _, other := range EnabledAutomatic(cfg) {
		if other.Name == name {
			continue
		}
		state := st.Account(other.Name)
		if _, _, running := state.WeeklyStart(spec, group, now); running {
			continue
		}
		gs := state.Groups[group]
		if gs.Prime != nil && gs.Prime.FailureActive(spec, cfg, st, other.Name, group, now) && gs.NewestRead.Before(gs.Prime.FailedAt) {
			return other.Name, gs.Prime.FailedAt, true
		}
	}
	return "", time.Time{}, false
}

// PrimeDue reports whether account name should be primed for group at now.
func PrimeDue(spec *Spec, cfg Config, st State, name, group string, now time.Time) bool {
	if !spec.quotaReadable() {
		return false
	}
	account, ok := cfg.Find(name)
	if !ok || !account.Enabled || !account.Automatic {
		return false
	}
	for _, other := range EnabledAutomatic(cfg) {
		if p := st.Account(other.Name).Groups[group].Prime; p.InFlight(now) {
			return false
		}
	}
	if _, failedAt, found := unprobedOtherFailure(spec, cfg, st, name, group, now); found && now.Before(failedAt.Add(spec.pLimits().FailureGuard)) {
		return false
	}
	state := st.Account(name)
	if !state.AvailableFor(spec, account, group, now, spec.SoftSlots) || !state.Probing(now).IsZero() {
		return false
	}
	if _, _, running := state.WeeklyStart(spec, group, now); running {
		return false
	}
	if p := state.Groups[group].Prime; p != nil {
		if p.ExhaustedFor(spec, cfg, st, name, group, now) {
			return false
		}
		if _, retryAt, waiting := p.NextRetry(spec, cfg, st, name, group, now); waiting && now.Before(retryAt) {
			return false
		}
	}
	return SlotHoldUntil(spec, cfg, st, group, name, now).IsZero()
}

// NextPrimeCandidate returns the first account in group's slot plan that is
// due to be primed at now.
func NextPrimeCandidate(spec *Spec, cfg Config, st State, group string, now time.Time) (string, bool) {
	if !spec.quotaReadable() {
		return "", false
	}
	plan := PlanGroup(spec, cfg, st, group, now)
	for _, slot := range plan.Slots {
		if PrimeDue(spec, cfg, st, slot.Account, group, now) {
			return slot.Account, true
		}
	}
	return "", false
}

// PrimeNext checks group for an account due to be primed and primes it once.
func (s Store) PrimeNext(
	ctx context.Context,
	group string,
	nowFn func() time.Time,
	probeFn func(ctx context.Context, account string, groups []string) (bool, error),
	runFn func(ctx context.Context, account, group string) error,
) (account string, ran bool, err error) {
	if !s.Spec.quotaReadable() || runFn == nil {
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
	name, ok := NextPrimeCandidate(s.Spec, cfg, st, group, now)
	if !ok {
		return "", false, nil
	}
	if probeFn != nil {
		if failedAcct, _, found := unprobedOtherFailure(s.Spec, cfg, st, name, group, now); found {
			if _, probeErr := probeFn(ctx, failedAcct, []string{group}); probeErr != nil {
				return failedAcct, false, probeErr
			}
			if ctx.Err() != nil {
				return "", false, ctx.Err()
			}
			cfg, st, err = s.Load()
			if err != nil {
				return "", false, err
			}
			now = clock().UTC()
			if !PrimeDue(s.Spec, cfg, st, name, group, now) {
				return "", false, nil
			}
		}
	}
	if probeFn != nil && st.Account(name).LacksReading(s.Spec, []string{group}, now) {
		if _, probeErr := probeFn(ctx, name, []string{group}); probeErr != nil {
			return name, false, probeErr
		}
		if ctx.Err() != nil {
			return "", false, ctx.Err()
		}
	}

	var startedAt time.Time
	claimed := false
	now = clock().UTC()
	limits := s.Spec.limits()
	pLimits := s.Spec.pLimits()
	scan := s.Spec.scanRunning()
	if scan.Err != nil {
		return "", false, scan.Err
	}
	err = s.Update(now, func(cfg *Config, st *State) ([]Event, error) {
		if !PrimeDue(s.Spec, *cfg, *st, name, group, now) {
			return nil, nil
		}
		if scan.Took > limits.Scan || hasRunningUnstartedGroupJob(s.Spec, *cfg, *st, scan.Running, name, group, now) {
			return nil, nil
		}
		for _, a := range cfg.Accounts {
			if scan.Missed(*st, a.Name) {
				return nil, nil
			}
		}
		*st = st.Clone()
		acc := st.Account(name)
		gs := acc.Groups[group]
		p := gs.Prime.Clone()
		if p == nil {
			p = &PrimeRecord{}
		}
		if !p.FailureActive(s.Spec, *cfg, *st, name, group, now) {
			p.Failures, p.FailedAt, p.Error = 0, time.Time{}, ""
		}
		startedAt = clock().UTC()
		p.InFlightUntil = startedAt.Add(pLimits.InFlight)
		gs.Prime = p
		acc.Groups[group] = gs
		st.Accounts[name] = acc
		claimed = true
		return nil, nil
	})
	if err != nil || !claimed {
		return "", false, err
	}

	primeCtx, cancel := context.WithTimeout(ctx, pLimits.Timeout)
	defer cancel()
	runErr := runFn(primeCtx, name, group)

	finishNow := clock().UTC()
	updateErr := s.Update(finishNow, func(cfg *Config, st *State) ([]Event, error) {
		if !cfg.Has(name) {
			return nil, nil
		}
		*st = st.Clone()
		acc := st.Account(name)
		gs := acc.Groups[group]
		p := gs.Prime.Clone()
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
				Model:   s.Spec.primeModel(group),
			})
		case ctx.Err() != nil && errors.Is(runErr, ctx.Err()):
		default:
			p.Failures++
			p.FailedAt = finishNow
			p.Error = ShortPrimeError(runErr.Error())
			events = append(events, Event{
				At:      finishNow,
				Kind:    EventPrimeFailed,
				Account: name,
				Group:   group,
				Model:   s.Spec.primeModel(group),
				Text:    p.Error,
			})
		}
		if p.Empty() {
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

func hasRunningUnstartedGroupJob(spec *Spec, cfg Config, st State, running map[string][]RunningJob, name, group string, now time.Time) bool {
	if hasRunningGroupJob(running[name], group) {
		return true
	}
	for _, other := range EnabledAutomatic(cfg) {
		if other.Name == name {
			continue
		}
		if _, _, isRunning := st.Account(other.Name).WeeklyStart(spec, group, now); isRunning {
			continue
		}
		if hasRunningGroupJob(running[other.Name], group) {
			return true
		}
	}
	return false
}

func hasRunningGroupJob(jobs []RunningJob, group string) bool {
	for _, job := range jobs {
		if job.Group == "" || job.Group == group {
			return true
		}
	}
	return false
}

// RunPrimeJob runs one priming job as an ordinary pinned peeragent CLI job.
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
	env := primeEnv(os.Environ(), s.Spec.RootEnv, s.Root)
	pLimits := s.Spec.pLimits()

	launchArgs := []string{
		"--agent", s.Spec.Agent,
		"--account", account,
		"--model", s.Spec.primeModel(group),
		"--effort", "low",
		"--no-preamble",
		"--sandbox",
		"--cwd", primeDir,
		"--json",
		"--", PrimePrompt,
	}
	if runtime.GOOS != "windows" {
		launchArgs = append([]string{"--async"}, launchArgs...)
	}
	launchOut, launchErrOut, launchErr := runOwnedCLI(ctx, exe, launchArgs, primeDir, env)
	if ctx.Err() != nil {
		var partial result.Result
		if json.Unmarshal(bytes.TrimSpace(launchOut), &partial) == nil && partial.Metadata.JobID != "" {
			cancelPrimeJob(exe, partial.Metadata.JobID, primeDir, env, pLimits.CancelTimeout)
		}
		return primeContextError(ctx)
	}
	var launchRes result.Result
	if json.Unmarshal(bytes.TrimSpace(launchOut), &launchRes) != nil || launchRes.Status == "" {
		if launchErr != nil {
			return errors.New(FormatPrimeFailure(result.Result{}, launchErr, string(launchErrOut)))
		}
		return errors.New("priming launch returned no job result")
	}
	jobID := launchRes.Metadata.JobID
	if launchRes.Status != result.StatusRunning || jobID == "" {
		if launchRes.Status == result.StatusSuccess && launchErr == nil {
			return nil
		}
		return errors.New(FormatPrimeFailure(launchRes, launchErr, string(launchErrOut)))
	}

	waitArgs := []string{"--wait", jobID, "--cwd", primeDir, "--json"}
	waitOut, waitErrOut, waitErr := runOwnedCLI(ctx, exe, waitArgs, primeDir, env)
	if ctx.Err() != nil {
		cancelPrimeJob(exe, jobID, primeDir, env, pLimits.CancelTimeout)
		return primeContextError(ctx)
	}
	var waitRes result.Result
	if json.Unmarshal(bytes.TrimSpace(waitOut), &waitRes) == nil && waitRes.Status != "" {
		if waitRes.Status == result.StatusSuccess && waitErr == nil {
			return nil
		}
		return errors.New(FormatPrimeFailure(waitRes, waitErr, string(waitErrOut)))
	}
	if waitErr != nil {
		return errors.New(FormatPrimeFailure(result.Result{}, waitErr, string(waitErrOut)))
	}
	return nil
}

func runOwnedCLI(ctx context.Context, exe string, args []string, dir string, env []string) (stdout, stderr []byte, err error) {
	cmd := exec.Command(exe, args...)
	cmd.Dir = dir
	cmd.Env = env
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	owned, err := executil.StartOwned(cmd)
	if err != nil {
		return nil, nil, fmt.Errorf("start peeragent: %w", err)
	}
	select {
	case <-owned.Exited():
	case <-ctx.Done():
		_ = owned.Stop()
	}
	reapErr := owned.Reap()
	return outBuf.Bytes(), errBuf.Bytes(), reapErr
}

func cancelPrimeJob(exe, jobID, dir string, env []string, timeout time.Duration) {
	cancelCtx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	_, _, _ = runOwnedCLI(cancelCtx, exe, []string{"--cancel", jobID, "--cwd", dir, "--json"}, dir, env)
}

func primeContextError(ctx context.Context) error {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return errors.New("priming job timed out and was cancelled")
	}
	return ctx.Err()
}

func primeEnv(env []string, rootEnv, root string) []string {
	drop := []string{
		rootEnv + "=",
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
	return append(out, rootEnv+"="+root)
}

var primeURLPattern = regexp.MustCompile(`https?://\S+`)

// FormatPrimeFailure produces a single short line suitable for prime.json,
// the event log, and the page without copying verification URLs.
func FormatPrimeFailure(res result.Result, err error, stderr string) string {
	if res.Status == result.StatusAuthRequired {
		lower := strings.ToLower(res.Summary)
		if strings.Contains(lower, "verif") || strings.Contains(lower, "validation_required") {
			return "needs verifying"
		}
		return "needs sign-in"
	}
	if msg := strings.TrimSpace(res.Summary); msg != "" {
		return ShortPrimeError(msg)
	}
	if res.Status != "" {
		return fmt.Sprintf("priming job ended with status %s", res.Status)
	}
	if msg := strings.TrimSpace(stderr); msg != "" && err != nil {
		return ShortPrimeError(fmt.Sprintf("%v: %s", err, msg))
	}
	if err != nil {
		return ShortPrimeError(err.Error())
	}
	return "priming job failed"
}

// ShortPrimeError collapses an error to one bounded line (160 runes) and
// avoids copying verification URLs into priming records or events.
func ShortPrimeError(text string) string {
	text = termtext.Strip(text)
	lower := strings.ToLower(text)
	if (strings.Contains(lower, "verif") || strings.Contains(lower, "validation_required")) && primeURLPattern.MatchString(text) {
		return "needs verifying"
	}
	line, _, _ := strings.Cut(strings.TrimSpace(text), "\n")
	line = strings.TrimSpace(primeURLPattern.ReplaceAllString(line, "[link omitted]"))
	line = strings.Join(strings.Fields(line), " ")
	runes := []rune(line)
	if len(runes) > 160 {
		return string(runes[:159]) + "…"
	}
	if line == "" {
		return "priming job failed"
	}
	return line
}
