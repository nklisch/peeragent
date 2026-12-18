package executil

import (
	"context"
	"crypto/rand"
	"os/exec"
	"runtime"
	"strings"
	"time"
)

// Allow room for the harness, its tools and a heavy client. Throttle a
// direct build before it can consume a workstation's remaining RAM.
type memoryLimits struct{ high, max, swap string }

var jobLimits = memoryLimits{"6G", "8G", "1G"}

type memoryKey struct{}
type memoryGuard struct {
	runner, control string
	limits          memoryLimits
	units           []string
}

func (g *memoryGuard) args() []string {
	return []string{"--user", "--scope", "--quiet", "--expand-environment=no", "--description=Peer agent",
		"-p", "MemoryHigh=" + g.limits.high, "-p", "MemoryMax=" + g.limits.max, "-p", "MemorySwapMax=" + g.limits.swap, "-p", "OOMPolicy=kill"}
}

// WithMemoryGuard keeps the reporting worker outside the scope. Probe the
// actual user manager and properties before launch. Never replay a target
// after a failed start, which could duplicate work.
func WithMemoryGuard(ctx context.Context) (context.Context, func(*Result)) {
	return withMemoryLimits(ctx, jobLimits)
}

func withMemoryLimits(ctx context.Context, limits memoryLimits) (context.Context, func(*Result)) {
	fallback := func(r *Result) {
		r.MemoryGuard = "unavailable: systemd user scope on " + runtime.GOOS + "; running without memory limits"
	}
	if runtime.GOOS != "linux" {
		return ctx, fallback
	}
	runner, err := exec.LookPath("systemd-run")
	if err != nil {
		return ctx, fallback
	}
	control, err := exec.LookPath("systemctl")
	if err != nil {
		return ctx, fallback
	}
	g := &memoryGuard{runner: runner, control: control, limits: limits}
	probe, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if exec.CommandContext(probe, runner, append(g.args(), "--", "/bin/true")...).Run() != nil {
		return ctx, fallback
	}
	return context.WithValue(ctx, memoryKey{}, g), g.finish
}

// Each successive pool attempt gets a fresh scope. systemd-run --scope
// execs the target in place, retaining the owned process group and pipes.
func guardCommand(ctx context.Context, cmd *exec.Cmd) {
	g, _ := ctx.Value(memoryKey{}).(*memoryGuard)
	if g == nil || cmd.Err != nil {
		return
	}
	unit := "peeragent-" + strings.ToLower(rand.Text()) + ".scope"
	g.units = append(g.units, unit)
	args := append(g.args(), "--unit="+unit, "--", cmd.Path)
	cmd.Path = g.runner
	cmd.Args = append(append([]string{g.runner}, args...), cmd.Args[1:]...)
}

func (g *memoryGuard) finish(r *Result) {
	if len(g.units) == 0 {
		return
	}
	r.MemoryGuard = "systemd user scope: MemoryHigh=" + g.limits.high + " MemoryMax=" + g.limits.max + " MemorySwapMax=" + g.limits.swap
	for _, unit := range g.units {
		if !g.oomKilled(unit) {
			continue
		}
		r.Failure = "memory_limit"
		r.FailureMessage = "peer job exceeded MemoryMax=" + g.limits.max + "; route builds through heavy"
		r.ExitCode = 137
		r.UsageLimited, r.AuthRequired, r.Interrupted, r.OutputLimit, r.CapacityExhausted = false, false, false, false, false
		r.RawStderr = strings.TrimSpace(r.RawStderr + "\n" + r.FailureMessage)
		r.Stderr = strings.TrimSpace(r.Stderr + "\n" + r.FailureMessage)
	}
}

// Failed scopes retain their result until reset. A signal alone could
// equally be a cancellation or a normal completion cleanup.
func (g *memoryGuard) oomKilled(unit string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, g.control, "--user", "show", "-p", "Result", "--value", unit).Output()
	if err != nil || strings.TrimSpace(string(out)) != "oom-kill" {
		return false
	}
	_ = exec.CommandContext(ctx, g.control, "--user", "reset-failed", unit).Run()
	return true
}
