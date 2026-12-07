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
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/nklisch/peeragent/internal/executil"
	"github.com/nklisch/peeragent/internal/gemini"
	"github.com/nklisch/peeragent/internal/result"
)

// PrimePrompt is the tiny prompt a priming job sends to start an account's
// weekly quota window at its stagger slot.
const PrimePrompt = "Reply with OK."

// primeLimits bound priming retries, leases, and timeouts. Tests may shorten
// retryDelays, timeout, or failureGuard.
var primeLimits = struct {
	// retryDelays are the backoff waits before each retry after a failed
	// priming attempt (1m, 10m, 1h -> 3 retries, 4 total attempts per slot).
	retryDelays []time.Duration
	// timeout bounds one priming job before it is cancelled via --cancel.
	timeout time.Duration
	// cancelTimeout bounds the `peeragent --cancel` cleanup call.
	cancelTimeout time.Duration
	// inFlight is the lease while a priming job runs; slightly longer than
	// timeout+cancelTimeout so a crashed process's lease lapses cleanly.
	inFlight time.Duration
	// failureGuard holds other accounts in the same group from priming right
	// after an unprobed priming failure, preventing lockstep if that failed
	// run actually started the week.
	failureGuard time.Duration
}{
	retryDelays:   []time.Duration{time.Minute, 10 * time.Minute, time.Hour},
	timeout:       3 * time.Minute,
	cancelTimeout: 15 * time.Second,
	inFlight:      4 * time.Minute,
	failureGuard:  10 * time.Minute,
}

func maxPrimeAttempts() int { return len(primeLimits.retryDelays) + 1 }

// PrimeRecord tracks priming execution for one account and quota group so a
// slot is primed at most once a week, failures back off across the slot before
// giving up until the next slot, and a serve restart never loops.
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

// failureActive reports whether a previous priming failure still belongs to
// the account's current slot: it clears after WeekLength or once another
// enabled automatic account in the group starts a new week after FailedAt
// (starting a fresh slot cycle).
func (p *PrimeRecord) failureActive(cfg Config, st State, name, group string, now time.Time) bool {
	if p == nil || p.Failures == 0 || p.FailedAt.IsZero() || now.Sub(p.FailedAt) >= WeekLength {
		return false
	}
	for _, other := range enabledAutomatic(cfg) {
		if other.Name == name {
			continue
		}
		if start, _, running := st.account(other.Name).weeklyStart(group, now); running && start.After(p.FailedAt) {
			return false
		}
	}
	return true
}

func (p *PrimeRecord) exhaustedFor(cfg Config, st State, name, group string, now time.Time) bool {
	return p.failureActive(cfg, st, name, group, now) && p.Failures >= maxPrimeAttempts()
}

// nextRetry returns the upcoming retry number (1..len(retryDelays)) and time
// when a failed priming attempt is waiting to retry.
func (p *PrimeRecord) nextRetry(cfg Config, st State, name, group string, now time.Time) (retry int, at time.Time, ok bool) {
	if !p.failureActive(cfg, st, name, group, now) || p.Failures >= maxPrimeAttempts() {
		return 0, time.Time{}, false
	}
	delay := primeLimits.retryDelays[p.Failures-1]
	return p.Failures, p.FailedAt.Add(delay).UTC(), true
}

// PrimeModel is the model alias peeragent uses to prime a quota group.
func PrimeModel(group string) string {
	if group == gemini.QuotaGroupNonGoogle {
		return "opus"
	}
	return "neon"
}

// unprobedOtherFailure reports whether another unstarted enabled automatic
// account in group failed priming and has not had a fresh reading since its
// failure.
func unprobedOtherFailure(cfg Config, st State, name, group string, now time.Time) (string, time.Time, bool) {
	for _, other := range enabledAutomatic(cfg) {
		if other.Name == name {
			continue
		}
		state := st.account(other.Name)
		if _, _, running := state.weeklyStart(group, now); running {
			continue
		}
		gs := state.Groups[group]
		if gs.Prime != nil && gs.Prime.failureActive(cfg, st, other.Name, group, now) && gs.NewestRead.Before(gs.Prime.FailedAt) {
			return other.Name, gs.Prime.FailedAt, true
		}
	}
	return "", time.Time{}, false
}

// PrimeDue reports whether account name should be primed for group at now:
// enabled, automatic, signed in, not cooling or held, no probe in flight, no
// weekly window already running (five-hour windows are never primed), its
// stagger slot has arrived, no priming job or unprobed recent failure is
// guarding the group, and it has not exhausted its retries for this slot.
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
	for _, other := range enabledAutomatic(cfg) {
		if p := st.account(other.Name).Groups[group].Prime; p.inFlight(now) {
			return false
		}
	}
	// Guard against lockstep after another account's unprobed failure.
	if _, failedAt, found := unprobedOtherFailure(cfg, st, name, group, now); found && now.Before(failedAt.Add(primeLimits.failureGuard)) {
		return false
	}
	state := st.account(name)
	if !state.available(group, now) || !state.probing(now).IsZero() {
		return false
	}
	if _, _, running := state.weeklyStart(group, now); running {
		return false
	}
	if p := state.Groups[group].Prime; p != nil {
		if p.exhaustedFor(cfg, st, name, group, now) {
			return false
		}
		if _, retryAt, waiting := p.nextRetry(cfg, st, name, group, now); waiting && now.Before(retryAt) {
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
// found and no job is running on that account (or any other unstarted account)
// in that group, primes it once. If probeFn is non-nil, it probes any
// previously failed unstarted account in the group first (so a failed prime
// that actually started a week cannot trigger lockstep) and probes the target
// account when it lacks a fresh reading (capturing the pre-prime reading).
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
	// If another unstarted account in this group failed priming and has not
	// been read since, probe it first so we know whether its week started
	// before moving on to name.
	if probeFn != nil {
		if failedAcct, _, found := unprobedOtherFailure(cfg, st, name, group, now); found {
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
			if !PrimeDue(cfg, st, name, group, now) {
				return "", false, nil
			}
		}
	}
	// Capture a fresh reading before priming when none counts, confirming the
	// week is still unstarted and recording the pre-prime quota fraction.
	if probeFn != nil && st.account(name).lacksReading([]string{group}, now) {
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
	err = s.Update(now, func(cfg *Config, st *State) ([]Event, error) {
		if !PrimeDue(*cfg, *st, name, group, now) {
			return nil, nil
		}
		scan := time.Now()
		running, err := runningJobs()
		if err != nil {
			return nil, err
		}
		if time.Since(scan) > quotaLimits.scan || hasRunningUnstartedGroupJob(*cfg, *st, running, name, group, now) {
			return nil, nil
		}
		*st = st.clone()
		acc := st.account(name)
		gs := acc.Groups[group]
		p := gs.Prime.clone()
		if p == nil {
			p = &PrimeRecord{}
		}
		// If a previous slot's failure expired (e.g. a new slot arrived after
		// another account started), start the new slot's attempt count cleanly.
		if !p.failureActive(*cfg, *st, name, group, now) {
			p.Failures, p.FailedAt, p.Error = 0, time.Time{}, ""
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
			p.Error = shortPrimeError(runErr.Error())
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

// hasRunningUnstartedGroupJob reports whether name has any running job in
// group, or whether any other unstarted enabled automatic account in group has
// a running job in group (which is already starting its weekly window and must
// not collide with a lockstep prime).
func hasRunningUnstartedGroupJob(cfg Config, st State, running map[string][]RunningJob, name, group string, now time.Time) bool {
	if hasRunningGroupJob(running[name], group) {
		return true
	}
	for _, other := range enabledAutomatic(cfg) {
		if other.Name == name {
			continue
		}
		if _, _, isRunning := st.account(other.Name).weeklyStart(group, now); isRunning {
			continue
		}
		if hasRunningGroupJob(running[other.Name], group) {
			return true
		}
	}
	return false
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

// RunPrimeJob runs one priming job as an ordinary pinned peeragent CLI job
// (`--async --account NAME --model MODEL --effort low --no-preamble --sandbox`)
// followed by `--wait JOB`. On timeout or cancellation, it stops the detached
// worker and its agy through `peeragent --cancel JOB` using the job id handle
// returned by `--async`.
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
	env := primeEnv(os.Environ(), s.Root)

	// On Windows the job runs in the foreground, inside the Job Object
	// runOwnedCLI holds: a detached worker started by --async would join
	// that job and end with its launcher, and --cancel cannot reach a
	// Windows worker anyway. A timeout then ends the whole tree at once.
	launchArgs := []string{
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
	if runtime.GOOS != "windows" {
		launchArgs = append([]string{"--async"}, launchArgs...)
	}
	launchOut, launchErrOut, launchErr := runOwnedCLI(ctx, exe, launchArgs, primeDir, env)
	if ctx.Err() != nil {
		// If the async launch had already printed a job id before cancel, cancel it.
		var partial result.Result
		if json.Unmarshal(bytes.TrimSpace(launchOut), &partial) == nil && partial.Metadata.JobID != "" {
			cancelPrimeJob(exe, partial.Metadata.JobID, primeDir, env)
		}
		return primeContextError(ctx)
	}
	var launchRes result.Result
	if json.Unmarshal(bytes.TrimSpace(launchOut), &launchRes) != nil || launchRes.Status == "" {
		if launchErr != nil {
			return errors.New(formatPrimeFailure(result.Result{}, launchErr, string(launchErrOut)))
		}
		return errors.New("priming launch returned no job result")
	}
	jobID := launchRes.Metadata.JobID
	if launchRes.Status != result.StatusRunning || jobID == "" {
		if launchRes.Status == result.StatusSuccess && launchErr == nil {
			return nil
		}
		return errors.New(formatPrimeFailure(launchRes, launchErr, string(launchErrOut)))
	}

	waitArgs := []string{"--wait", jobID, "--cwd", primeDir, "--json"}
	waitOut, waitErrOut, waitErr := runOwnedCLI(ctx, exe, waitArgs, primeDir, env)
	if ctx.Err() != nil {
		cancelPrimeJob(exe, jobID, primeDir, env)
		return primeContextError(ctx)
	}
	var waitRes result.Result
	if json.Unmarshal(bytes.TrimSpace(waitOut), &waitRes) == nil && waitRes.Status != "" {
		if waitRes.Status == result.StatusSuccess && waitErr == nil {
			return nil
		}
		return errors.New(formatPrimeFailure(waitRes, waitErr, string(waitErrOut)))
	}
	if waitErr != nil {
		return errors.New(formatPrimeFailure(result.Result{}, waitErr, string(waitErrOut)))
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

// cancelPrimeJob cancels a detached priming worker and its agy using the job
// id returned at launch.
func cancelPrimeJob(exe, jobID, dir string, env []string) {
	cancelCtx, cancel := context.WithTimeout(context.Background(), primeLimits.cancelTimeout)
	defer cancel()
	_, _, _ = runOwnedCLI(cancelCtx, exe, []string{"--cancel", jobID, "--cwd", dir, "--json"}, dir, env)
}

func primeContextError(ctx context.Context) error {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return errors.New("priming job timed out and was cancelled")
	}
	return ctx.Err()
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

var primeURLPattern = regexp.MustCompile(`https?://\S+`)

// formatPrimeFailure produces a single short line suitable for prime.json,
// events.jsonl, and the page without copying verification URLs.
func formatPrimeFailure(res result.Result, err error, stderr string) string {
	if res.Status == result.StatusAuthRequired {
		lower := strings.ToLower(res.Summary)
		if strings.Contains(lower, "verif") || strings.Contains(lower, "validation_required") {
			return "needs verifying"
		}
		return "needs sign-in"
	}
	if msg := strings.TrimSpace(res.Summary); msg != "" {
		return shortPrimeError(msg)
	}
	if res.Status != "" {
		return fmt.Sprintf("priming job ended with status %s", res.Status)
	}
	if msg := strings.TrimSpace(stderr); msg != "" && err != nil {
		return shortPrimeError(fmt.Sprintf("%v: %s", err, msg))
	}
	if err != nil {
		return shortPrimeError(err.Error())
	}
	return "priming job failed"
}

// shortPrimeError collapses an error to one bounded line (160 runes) and
// avoids copying verification URLs into priming records or events.
func shortPrimeError(text string) string {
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
