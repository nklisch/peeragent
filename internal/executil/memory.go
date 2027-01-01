package executil

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// PeerSlice holds all peer target attempt scopes under one shared memory total.
	PeerSlice = "peeragent.slice"
	// WorkerSlice holds peeragent's own worker processes outside the capped peer slice.
	WorkerSlice = "peerworkers.slice"
	// ScopeEnvVar overrides scope enforcement: required, best-effort, or off.
	ScopeEnvVar = "PEERAGENT_SCOPE"

	FailureMemoryLimit      = "memory_limit"
	FailureLocalStall       = "local_stall"
	FailureScopeUnavailable = "scope_unavailable"
)

// ErrScopeUnavailable reports that Linux's user service manager is present
// (tools and user bus exist) but could not start a scope or move a worker.
var ErrScopeUnavailable = errors.New("systemd user scope unavailable")

// ScopeMode controls how Linux systemd user scopes are enforced.
type ScopeMode string

const (
	ScopeRequired   ScopeMode = "required"
	ScopeBestEffort ScopeMode = "best-effort"
	ScopeOff        ScopeMode = "off"
)

// MemoryStats records the final attempt's slice ceiling, peak usage, and kernel
// out-of-memory kills.
type MemoryStats struct {
	TotalGiB float64 `json:"total_gib,omitempty"`
	PeakGiB  float64 `json:"peak_gib,omitempty"`
	OOMKills int     `json:"oom_kills"`
}

// MemoryGuardOptions configures scope containment for one execution.
type MemoryGuardOptions struct {
	// JobID names scopes as peeragent-<JobID>-<n>.scope; falls back to
	// JobID(ctx) or a random token for direct non-job runs.
	JobID string
	// Slice overrides PeerSlice for isolated tests; must contain no hyphen
	// unless nested slices are intended.
	Slice string
	// AttemptCounter shares monotonic attempt numbering across retries of one job.
	AttemptCounter *atomic.Int32
	// OnScopeStart runs before each attempt starts so the worker can persist
	// scope and memory_guard in job.json under the job lock.
	OnScopeStart func(unit, memoryGuard string) error
	// OnOOMKill runs when an attempt's scope kill counter rises.
	OnOOMKill func(unit string, count int)
}

var (
	// scopeStopGrace is the SIGTERM-to-SIGKILL grace carried by each attempt scope.
	scopeStopGrace = 8 * time.Second
	// scopeProbeTimeout bounds one probe call to systemd-run.
	scopeProbeTimeout = 5 * time.Second
	// scopeProbeWindow bounds retries when a present user service manager fails to answer.
	scopeProbeWindow         = 30 * time.Second
	scopeProbeInitialBackoff = 500 * time.Millisecond
	scopeProbeMaxBackoff     = 5 * time.Second
	// workerMoveTimeout bounds waiting for /proc/<pid>/cgroup after moving a worker.
	workerMoveTimeout = 2 * time.Second
)

const (
	gibBytes            = 1 << 30
	defaultMaxCapBytes  = 14 * gibBytes
	defaultSwapCapBytes = 4 * gibBytes
)

// ParseScopeMode validates PEERAGENT_SCOPE. Empty defaults to required.
func ParseScopeMode(raw string) (ScopeMode, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", string(ScopeRequired):
		return ScopeRequired, nil
	case string(ScopeBestEffort):
		return ScopeBestEffort, nil
	case string(ScopeOff):
		return ScopeOff, nil
	default:
		return "", fmt.Errorf("invalid %s=%q; valid values are required, best-effort, or off", ScopeEnvVar, raw)
	}
}

type memoryKey struct{}

type memoryGuard struct {
	runner, control string
	slice           string
	mode            ScopeMode
	jobID           string
	fallbackID      string
	guardDesc       string
	totalBytes      uint64
	attempts        *atomic.Int32
	onScopeStart    func(unit, memoryGuard string) error
	onOOMKill       func(unit string, count int)
}

// WithMemoryGuard probes Linux's systemd user service manager and configures
// per-attempt scope containment in peeragent.slice (or opts.Slice). When no
// user service manager exists (non-Linux, missing systemd tools, or no user
// bus), or when PEERAGENT_SCOPE=off, execution continues unbounded and records
// why in MemoryGuard. When a user service manager exists but does not answer
// the probe within 30 seconds under required mode, it returns
// ErrScopeUnavailable before any agent starts.
func WithMemoryGuard(ctx context.Context, opts ...MemoryGuardOptions) (context.Context, func(*Result), error) {
	var opt MemoryGuardOptions
	if len(opts) > 0 {
		opt = opts[0]
	}
	noop := func(*Result) {}
	mode, err := ParseScopeMode(os.Getenv(ScopeEnvVar))
	if err != nil {
		return ctx, noop, err
	}
	if mode == ScopeOff {
		desc := "off (PEERAGENT_SCOPE=off); running without scope or memory limits"
		if opt.OnScopeStart != nil {
			_ = opt.OnScopeStart("", desc)
		}
		return ctx, fallbackGuard(desc), nil
	}
	if runtime.GOOS != "linux" {
		desc := "unavailable: systemd user scope on " + runtime.GOOS + "; running without scope or memory limits"
		if opt.OnScopeStart != nil {
			_ = opt.OnScopeStart("", desc)
		}
		return ctx, fallbackGuard(desc), nil
	}
	runner, err := exec.LookPath("systemd-run")
	if err != nil {
		desc := "unavailable: systemd-run not found; running without scope or memory limits"
		if opt.OnScopeStart != nil {
			_ = opt.OnScopeStart("", desc)
		}
		return ctx, fallbackGuard(desc), nil
	}
	control, err := exec.LookPath("systemctl")
	if err != nil {
		desc := "unavailable: systemctl not found; running without scope or memory limits"
		if opt.OnScopeStart != nil {
			_ = opt.OnScopeStart("", desc)
		}
		return ctx, fallbackGuard(desc), nil
	}
	if !hasUserBus() {
		desc := "unavailable: no systemd user bus; running without scope or memory limits"
		if opt.OnScopeStart != nil {
			_ = opt.OnScopeStart("", desc)
		}
		return ctx, fallbackGuard(desc), nil
	}
	slice := opt.Slice
	if slice == "" {
		slice = PeerSlice
	}
	if err := probeUserScope(ctx, runner, slice, mode); err != nil {
		if errors.Is(err, context.Canceled) {
			return ctx, noop, err
		}
		if mode == ScopeBestEffort {
			desc := "best-effort: systemd user scope probe failed; running without scope or memory limits (PEERAGENT_SCOPE=best-effort)"
			if opt.OnScopeStart != nil {
				_ = opt.OnScopeStart("", desc)
			}
			return ctx, fallbackGuard(desc), nil
		}
		return ctx, noop, fmt.Errorf("%w: %v (override with %s=best-effort or off)", ErrScopeUnavailable, err, ScopeEnvVar)
	}

	totalBytes, swapBytes := ensureSliceMemoryLimits(ctx, control, slice)
	guardDesc := formatMemoryGuard(slice, totalBytes, swapBytes, mode)
	jobID := opt.JobID
	if jobID == "" {
		jobID = JobID(ctx)
	}
	counter := opt.AttemptCounter
	if counter == nil {
		counter = jobAttemptCounter(ctx)
	}
	if counter == nil {
		counter = &atomic.Int32{}
	}
	g := &memoryGuard{
		runner:       runner,
		control:      control,
		slice:        slice,
		mode:         mode,
		jobID:        jobID,
		fallbackID:   strings.ToLower(rand.Text()),
		guardDesc:    guardDesc,
		totalBytes:   totalBytes,
		attempts:     counter,
		onScopeStart: opt.OnScopeStart,
		onOOMKill:    opt.OnOOMKill,
	}
	return context.WithValue(ctx, memoryKey{}, g), g.finish, nil
}

func fallbackGuard(desc string) func(*Result) {
	return func(r *Result) {
		if r != nil && r.MemoryGuard == "" {
			r.MemoryGuard = desc
		}
	}
}

func probeUserScope(ctx context.Context, runner, slice string, mode ScopeMode) error {
	runOnce := func() error {
		probeCtx, cancel := context.WithTimeout(ctx, scopeProbeTimeout)
		defer cancel()
		unit := "peeragent-probe-" + strings.ToLower(rand.Text()) + ".scope"
		args := []string{
			"--user", "--scope",
			"--slice=" + slice,
			"--unit=" + unit,
			"--quiet",
			"--collect",
			"--expand-environment=no",
			"--description=Peer agent probe",
			"-p", "OOMPolicy=continue",
			"--", "/bin/true",
		}
		out, err := exec.CommandContext(probeCtx, runner, args...).CombinedOutput()
		if err != nil {
			msg := strings.TrimSpace(string(out))
			if msg != "" {
				return fmt.Errorf("systemd user scope probe failed: %w: %s", err, msg)
			}
			return fmt.Errorf("systemd user scope probe failed: %w", err)
		}
		return nil
	}
	if mode == ScopeBestEffort {
		return runOnce()
	}
	deadline := time.Now().Add(scopeProbeWindow)
	backoff := scopeProbeInitialBackoff
	var lastErr error
	for {
		if err := ctx.Err(); err != nil {
			if lastErr != nil {
				return fmt.Errorf("%w: %v", err, lastErr)
			}
			return err
		}
		if err := runOnce(); err == nil {
			return nil
		} else {
			lastErr = err
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return lastErr
		}
		sleep := backoff
		if sleep > remaining {
			sleep = remaining
		}
		timer := time.NewTimer(sleep)
		select {
		case <-ctx.Done():
			timer.Stop()
			return fmt.Errorf("%w: %v", ctx.Err(), lastErr)
		case <-timer.C:
		}
		backoff *= 2
		if backoff > scopeProbeMaxBackoff {
			backoff = scopeProbeMaxBackoff
		}
	}
}

func ensureSliceMemoryLimits(ctx context.Context, control, slice string) (totalBytes, swapBytes uint64) {
	totalBytes = readSlicePropertyBytes(ctx, control, slice, "MemoryMax")
	if totalBytes == 0 {
		if maxBytes, swap, ok := defaultSliceMemoryLimits(); ok {
			setCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			_ = exec.CommandContext(setCtx, control, "--user", "set-property", "--runtime", slice,
				"MemoryAccounting=yes",
				fmt.Sprintf("MemoryMax=%d", maxBytes),
				fmt.Sprintf("MemorySwapMax=%d", swap),
			).Run()
			cancel()
		}
		totalBytes = readSlicePropertyBytes(ctx, control, slice, "MemoryMax")
	}
	swapBytes = readSlicePropertyBytes(ctx, control, slice, "MemorySwapMax")
	return totalBytes, swapBytes
}

func readSlicePropertyBytes(ctx context.Context, control, slice, prop string) uint64 {
	showCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(showCtx, control, "--user", "show", "-p", prop, "--value", slice).Output()
	if err != nil {
		return 0
	}
	val := strings.TrimSpace(string(out))
	if val == "" || val == "infinity" || val == "max" || val == "[not set]" {
		return 0
	}
	n, err := strconv.ParseUint(val, 10, 64)
	if err != nil || n == math.MaxUint64 {
		return 0
	}
	return n
}

func formatMemoryGuard(slice string, totalBytes, swapBytes uint64, mode ScopeMode) string {
	parts := []string{"systemd user scope in " + slice + ":"}
	if totalBytes > 0 {
		parts = append(parts, fmt.Sprintf("MemoryMax=%.2fGiB", bytesToGiB(totalBytes)))
	} else {
		parts = append(parts, "MemoryMax=unbounded")
	}
	if swapBytes > 0 {
		parts = append(parts, fmt.Sprintf("MemorySwapMax=%.2fGiB", bytesToGiB(swapBytes)))
	}
	parts = append(parts, "OOMPolicy=continue", fmt.Sprintf("(%s=%s)", ScopeEnvVar, mode))
	return strings.Join(parts, " ")
}

func bytesToGiB(b uint64) float64 {
	return math.Round((float64(b)/float64(gibBytes))*1000) / 1000
}

func (g *memoryGuard) scopeUnitName(attempt int32) string {
	base := g.jobID
	if base == "" {
		base = g.fallbackID
	}
	return fmt.Sprintf("peeragent-%s-%d.scope", base, attempt)
}

func (g *memoryGuard) finish(r *Result) {
	if r == nil {
		return
	}
	if r.MemoryGuard == "" {
		r.MemoryGuard = g.guardDesc
	}
	ApplyMemoryOutcome(r)
}

// ApplyMemoryOutcome labels a non-zero exit after an OOM kill in the final
// attempt's scope as memory_limit (exit 137). A clean exit (0) preserves the
// agent's own outcome while keeping Memory.OOMKills.
func ApplyMemoryOutcome(r *Result) {
	if r == nil || r.Memory == nil || r.Memory.OOMKills <= 0 {
		return
	}
	if r.ExitCode == 0 && r.Failure == "" {
		return
	}
	r.Failure = FailureMemoryLimit
	if r.Memory.TotalGiB > 0 {
		r.FailureMessage = fmt.Sprintf("peer job hit the peer memory limit (%.2f GiB, %d out-of-memory kill(s)); run builds and counts through heavy", r.Memory.TotalGiB, r.Memory.OOMKills)
	} else {
		r.FailureMessage = fmt.Sprintf("peer job had %d out-of-memory kill(s) at the peer memory limit; run builds and counts through heavy", r.Memory.OOMKills)
	}
	r.ExitCode = 137
	r.UsageLimited, r.AuthRequired, r.Interrupted, r.OutputLimit, r.CapacityExhausted = false, false, false, false, false
	r.RawStderr = strings.TrimSpace(r.RawStderr + "\n" + r.FailureMessage)
	r.Stderr = strings.TrimSpace(r.Stderr + "\n" + r.FailureMessage)
}

type attemptResult struct {
	memory      *MemoryStats
	leftRunning []string
	memoryGuard string
}

type attemptScope struct {
	guard *memoryGuard
	unit  string

	watchOnce sync.Once
	watching  bool
	stopCh    chan struct{}
	doneCh    chan struct{}

	mu          sync.Mutex
	oomKills    int
	notifiedOOM int
	peakBytes   uint64

	endOnce sync.Once
	outcome attemptResult
}

func beginAttemptScope(ctx context.Context, cmd *exec.Cmd) (*attemptScope, error) {
	g, _ := ctx.Value(memoryKey{}).(*memoryGuard)
	if g == nil || cmd.Err != nil {
		return nil, nil
	}
	n := g.attempts.Add(1)
	unit := g.scopeUnitName(n)
	if g.onScopeStart != nil {
		if err := g.onScopeStart(unit, g.guardDesc); err != nil {
			return nil, err
		}
	}
	graceSec := int(scopeStopGrace.Seconds())
	if graceSec < 1 {
		graceSec = 5
	}
	args := []string{
		"--user", "--scope",
		"--slice=" + g.slice,
		"--unit=" + unit,
		"--quiet",
		"--expand-environment=no",
		"--description=Peer agent",
		"-p", "OOMPolicy=continue",
		"-p", "MemoryAccounting=yes",
		"-p", fmt.Sprintf("TimeoutStopSec=%ds", graceSec),
		"--", cmd.Path,
	}
	cmd.Path = g.runner
	cmd.Args = append(append([]string{g.runner}, args...), cmd.Args[1:]...)
	return &attemptScope{
		guard:  g,
		unit:   unit,
		stopCh: make(chan struct{}),
		doneCh: make(chan struct{}),
	}, nil
}

func (a *attemptScope) startWatch() {
	if a == nil {
		return
	}
	a.watchOnce.Do(func() {
		a.watching = true
		go a.watch()
	})
}

func (a *attemptScope) recordSamples(oomKills int, peakBytes uint64) {
	var notifyCount int
	a.mu.Lock()
	if oomKills > a.oomKills {
		a.oomKills = oomKills
	}
	if peakBytes > a.peakBytes {
		a.peakBytes = peakBytes
	}
	if a.oomKills > a.notifiedOOM {
		a.notifiedOOM = a.oomKills
		notifyCount = a.oomKills
	}
	a.mu.Unlock()
	if notifyCount > 0 && a.guard.onOOMKill != nil {
		a.guard.onOOMKill(a.unit, notifyCount)
	}
}

func (a *attemptScope) end() attemptResult {
	if a == nil {
		return attemptResult{}
	}
	a.endOnce.Do(func() {
		// Read counters and surviving processes BEFORE stopping the scope.
		dir := scopeCgroupDir(a.guard.slice, a.unit)
		directOOM := readCgroupOOMKills(dir)
		directPeak := readCgroupPeakBytes(dir)
		leftRunning := readCgroupProcs(dir)

		if a.watching {
			close(a.stopCh)
			<-a.doneCh
		}
		a.recordSamples(directOOM, directPeak)

		_ = stopScopeWith(a.guard.control, a.unit)

		a.mu.Lock()
		kills := a.oomKills
		peak := a.peakBytes
		a.mu.Unlock()

		stats := &MemoryStats{OOMKills: kills}
		if a.guard.totalBytes > 0 {
			stats.TotalGiB = bytesToGiB(a.guard.totalBytes)
		}
		if peak > 0 {
			stats.PeakGiB = bytesToGiB(peak)
		}
		a.outcome = attemptResult{
			memory:      stats,
			leftRunning: leftRunning,
			memoryGuard: a.guard.guardDesc,
		}
	})
	return a.outcome
}

// scopeRef returns "<slice>/<unit>" when using a non-default slice, or just
// "<unit>" for the standard peeragent.slice.
func (a *attemptScope) scopeRef() string {
	if a == nil {
		return ""
	}
	if a.guard != nil && a.guard.slice != "" && a.guard.slice != PeerSlice {
		return a.guard.slice + "/" + a.unit
	}
	return a.unit
}

// StopScope stops a recorded peeragent attempt scope by unit name and waits
// until systemd reports it stopped. Stopping a scope that is already gone is a
// no-op.
func StopScope(unit string) error {
	if runtime.GOOS != "linux" || !isValidPeerScope(unit) {
		return nil
	}
	control, err := exec.LookPath("systemctl")
	if err != nil || !hasUserBus() {
		return nil
	}
	return stopScopeWith(control, unit)
}

func stopScopeWith(control, unit string) error {
	if !isValidPeerScope(unit) {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), scopeStopGrace+10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, control, "--user", "stop", unit).CombinedOutput()
	if err != nil {
		var exitErr *exec.ExitError
		msg := strings.TrimSpace(string(out))
		// systemctl exits 5 when the unit is not loaded (already gone or after reboot).
		if (errors.As(err, &exitErr) && exitErr.ExitCode() == 5) || strings.Contains(msg, "not loaded") {
			return nil
		}
		return fmt.Errorf("stop scope %s: %w: %s", unit, err, msg)
	}
	resetCtx, resetCancel := context.WithTimeout(context.Background(), 5*time.Second)
	_ = exec.CommandContext(resetCtx, control, "--user", "reset-failed", unit).Run()
	resetCancel()
	return nil
}

func isValidPeerScope(unit string) bool {
	return strings.HasPrefix(unit, "peeragent-") && strings.HasSuffix(unit, ".scope") && !strings.ContainsAny(unit, "/ \t\r\n")
}

// ScopeUnitName returns the innermost systemd unit (.scope, .service, or
// .slice) from a cgroup path, slice/unit pair, or bare unit name. It matches
// how heavy extracts client_scope from the 0:: line of /proc/<pid>/cgroup.
func ScopeUnitName(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	parts := strings.Split(raw, "/")
	for i := len(parts) - 1; i >= 0; i-- {
		seg := strings.TrimSpace(parts[i])
		if isSystemdUnitSegment(seg) {
			return seg
		}
	}
	return ""
}

func isSystemdUnitSegment(seg string) bool {
	for _, suffix := range []string{".scope", ".service", ".slice"} {
		if len(seg) > len(suffix) && strings.HasSuffix(seg, suffix) {
			return true
		}
	}
	return false
}

// ScopePressure reads a scope's own cgroup v2 memory.pressure and cpu.pressure
// "full" last-minute (avg60) percentages. Returns ok=false when no scope or
// pressure file is readable.
func ScopePressure(scopeRef string) (memFullAvg60, cpuFullAvg60 float64, ok bool) {
	if runtime.GOOS != "linux" || strings.TrimSpace(scopeRef) == "" {
		return 0, 0, false
	}
	slice, unit := PeerSlice, scopeRef
	if s, u, hasSlash := strings.Cut(scopeRef, "/"); hasSlash {
		slice, unit = s, u
	}
	return readScopePressureDir(scopeCgroupDir(slice, unit))
}

// MachinePressure is the whole machine's highest CPU, memory or IO pressure:
// the share of the last minute (avg60, percent) in which some task waited for
// it. A process waiting behind a busy disk's locks shows little pressure of
// its own, so a scope's figures can miss what holds it up. ok is false where
// the kernel reports none.
func MachinePressure() (someAvg60 float64, ok bool) {
	return readMachinePressureDir("/proc/pressure")
}

// CurrentScopeUnit returns the systemd unit name holding the current process
// on Linux, or "" elsewhere / when unavailable.
func CurrentScopeUnit() string {
	return currentScopeUnitLinux()
}

// ScopeUnitForPID returns the systemd unit name holding pid on Linux, or ""
// elsewhere / when unavailable.
func ScopeUnitForPID(pid int) string {
	return scopeUnitForPIDLinux(pid)
}

// HasAncestorPID reports whether pid equals ancestor or descends from ancestor
// in the OS process tree (bounded to 64 hops).
func HasAncestorPID(pid, ancestor int) bool {
	if pid <= 1 || ancestor <= 1 {
		return false
	}
	cur := pid
	for i := 0; i < 64 && cur > 1; i++ {
		if cur == ancestor {
			return true
		}
		parent := parentPIDLinux(cur)
		if parent <= 1 || parent == cur {
			return false
		}
		cur = parent
	}
	return false
}

// InPeerSlice reports whether the current process sits inside peeragent.slice.
func InPeerSlice() bool {
	return inPeerSliceLinux()
}

// MovePIDToWorkerScope moves pid into peeragent-worker-<jobID>.scope under
// peerworkers.slice and waits until /proc/<pid>/cgroup reflects the move.
// Returns (moved, err): on non-Linux, missing systemd tools, no user bus, or
// PEERAGENT_SCOPE=off, returns (false, nil).
func MovePIDToWorkerScope(pid int, jobID string) (bool, error) {
	if runtime.GOOS != "linux" || pid <= 1 || strings.TrimSpace(jobID) == "" {
		return false, nil
	}
	mode, err := ParseScopeMode(os.Getenv(ScopeEnvVar))
	if err != nil {
		return false, err
	}
	if mode == ScopeOff {
		return false, nil
	}
	if !hasUserBus() {
		return false, nil
	}
	busctl, err := exec.LookPath("busctl")
	if err != nil {
		return false, fmt.Errorf("%w: busctl not found", ErrScopeUnavailable)
	}
	unit := "peeragent-worker-" + jobID + ".scope"
	if err := movePIDToScopeLinux(busctl, pid, WorkerSlice, unit, "Peer agent worker"); err != nil {
		return false, fmt.Errorf("%w: %v", ErrScopeUnavailable, err)
	}
	return true, nil
}
