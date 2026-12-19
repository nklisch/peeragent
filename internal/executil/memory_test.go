package executil

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func requireSystemdUserBus(t *testing.T) {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("systemd user scopes require Linux")
	}
	if _, err := exec.LookPath("systemd-run"); err != nil {
		t.Skip("systemd-run unavailable")
	}
	if _, err := exec.LookPath("systemctl"); err != nil {
		t.Skip("systemctl unavailable")
	}
	if !hasUserBus() {
		t.Skip("no systemd user bus")
	}
}

// newTestSlice creates a throwaway top-level user slice (no hyphen, so systemd
// does not nest it under peeragent.slice) with the requested MemoryMax and
// cleans up both the slice and its runtime drop-in at test end.
func newTestSlice(t *testing.T, memoryMax, swapMax string) string {
	t.Helper()
	slice := fmt.Sprintf("peeragenttest%d%s.slice", os.Getpid(), strings.ToLower(rand.Text())[:6])
	args := []string{"--user", "set-property", "--runtime", slice, "MemoryAccounting=yes"}
	if memoryMax != "" {
		args = append(args, "MemoryMax="+memoryMax)
	}
	if swapMax != "" {
		args = append(args, "MemorySwapMax="+swapMax)
	}
	if out, err := exec.Command("systemctl", args...).CombinedOutput(); err != nil {
		t.Fatalf("configure test slice %s: %v %s", slice, err, out)
	}
	t.Cleanup(func() {
		_ = exec.Command("systemctl", "--user", "stop", slice).Run()
		dropin := filepath.Join(fmt.Sprintf("/run/user/%d/systemd/user.control", os.Getuid()), slice+".d")
		_ = os.RemoveAll(dropin)
		_ = exec.Command("systemctl", "--user", "daemon-reload").Run()
	})
	return slice
}

func TestMemoryGuardUnavailableAndOff(t *testing.T) {
	t.Run("missing tools", func(t *testing.T) {
		t.Setenv("PATH", t.TempDir())
		_, finish, err := WithMemoryGuard(t.Context())
		if err != nil {
			t.Fatalf("unexpected error with missing tools: %v", err)
		}
		var r Result
		finish(&r)
		if !strings.Contains(r.MemoryGuard, "without scope or memory limits") {
			t.Fatalf("MemoryGuard = %q", r.MemoryGuard)
		}
	})

	t.Run("no user bus", func(t *testing.T) {
		if runtime.GOOS != "linux" {
			t.Skip("Linux only")
		}
		t.Setenv("DBUS_SESSION_BUS_ADDRESS", "")
		t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
		_, finish, err := WithMemoryGuard(t.Context())
		if err != nil {
			t.Fatalf("unexpected error without user bus: %v", err)
		}
		var r Result
		finish(&r)
		if !strings.Contains(r.MemoryGuard, "no systemd user bus") {
			t.Fatalf("MemoryGuard = %q", r.MemoryGuard)
		}
	})

	t.Run("PEERAGENT_SCOPE=off", func(t *testing.T) {
		t.Setenv(ScopeEnvVar, "off")
		_, finish, err := WithMemoryGuard(t.Context())
		if err != nil {
			t.Fatalf("unexpected error with off: %v", err)
		}
		var r Result
		finish(&r)
		if !strings.Contains(r.MemoryGuard, "PEERAGENT_SCOPE=off") {
			t.Fatalf("MemoryGuard = %q", r.MemoryGuard)
		}
	})

	t.Run("invalid PEERAGENT_SCOPE refused", func(t *testing.T) {
		t.Setenv(ScopeEnvVar, "bogus")
		if _, _, err := WithMemoryGuard(t.Context()); err == nil {
			t.Fatal("expected error for invalid PEERAGENT_SCOPE")
		}
	})
}

func TestMemoryGuardProbeFailureRequiredBestEffortAndNoBus(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux only")
	}
	fakeBin := t.TempDir()
	writeStub := func(name, body string) {
		if err := os.WriteFile(filepath.Join(fakeBin, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeStub("systemd-run", "echo 'failed to connect' >&2; exit 1")
	writeStub("systemctl", "exit 0")

	// Shorten probe window so retries finish fast in the test.
	origWindow, origInit, origMax := scopeProbeWindow, scopeProbeInitialBackoff, scopeProbeMaxBackoff
	scopeProbeWindow = 120 * time.Millisecond
	scopeProbeInitialBackoff = 20 * time.Millisecond
	scopeProbeMaxBackoff = 40 * time.Millisecond
	t.Cleanup(func() {
		scopeProbeWindow, scopeProbeInitialBackoff, scopeProbeMaxBackoff = origWindow, origInit, origMax
	})

	busFile := filepath.Join(t.TempDir(), "bus")
	if err := os.WriteFile(busFile, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	t.Run("required fails as scope_unavailable when bus is present", func(t *testing.T) {
		t.Setenv("PATH", fakeBin)
		t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path="+busFile)
		t.Setenv(ScopeEnvVar, "required")
		_, _, err := WithMemoryGuard(t.Context())
		if !errors.Is(err, ErrScopeUnavailable) {
			t.Fatalf("got err=%v, want ErrScopeUnavailable", err)
		}
	})

	t.Run("best-effort falls back and says so", func(t *testing.T) {
		t.Setenv("PATH", fakeBin)
		t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path="+busFile)
		t.Setenv(ScopeEnvVar, "best-effort")
		_, finish, err := WithMemoryGuard(t.Context())
		if err != nil {
			t.Fatalf("best-effort failed: %v", err)
		}
		var r Result
		finish(&r)
		if !strings.Contains(r.MemoryGuard, "best-effort") {
			t.Fatalf("MemoryGuard = %q", r.MemoryGuard)
		}
	})

	t.Run("no user bus runs without failing", func(t *testing.T) {
		t.Setenv("PATH", fakeBin)
		t.Setenv("DBUS_SESSION_BUS_ADDRESS", "")
		t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
		t.Setenv(ScopeEnvVar, "required")
		_, finish, err := WithMemoryGuard(t.Context())
		if err != nil {
			t.Fatalf("no user bus failed: %v", err)
		}
		var r Result
		finish(&r)
		if !strings.Contains(r.MemoryGuard, "no systemd user bus") {
			t.Fatalf("MemoryGuard = %q", r.MemoryGuard)
		}
	})
}

func TestMemoryGuardStopsStrayBackgroundProcessAndOffLeavesIt(t *testing.T) {
	requireSystemdUserBus(t)
	slice := newTestSlice(t, "512M", "0")

	t.Run("scoped attempt stops setsid sleep on failure", func(t *testing.T) {
		pidFile := filepath.Join(t.TempDir(), "sleep.pid")
		var recordedScope string
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		ctx, finish, err := WithMemoryGuard(ctx, MemoryGuardOptions{
			JobID: "leaktest" + strconv.Itoa(os.Getpid()),
			Slice: slice,
			OnScopeStart: func(unit, _ string) error {
				recordedScope = unit
				return nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		script := fmt.Sprintf(`setsid sleep 600 </dev/null >/dev/null 2>&1 & echo $! > %q; sleep 0.1; exit 1`, pidFile)
		r, err := (OSRunner{}).Run(ctx, "/bin/sh", []string{"-c", script}, "", "")
		finish(&r)
		if err != nil || r.ExitCode != 1 {
			t.Fatalf("Run = %+v err=%v", r, err)
		}
		if recordedScope == "" || !strings.HasSuffix(recordedScope, "-1.scope") {
			t.Fatalf("recordedScope = %q, want *-1.scope", recordedScope)
		}
		rawPID, err := os.ReadFile(pidFile)
		if err != nil {
			t.Fatal(err)
		}
		sleepPID, err := strconv.Atoi(strings.TrimSpace(string(rawPID)))
		if err != nil || sleepPID <= 1 {
			t.Fatalf("bad sleep pid %q", string(rawPID))
		}
		t.Cleanup(func() { _ = syscall.Kill(sleepPID, syscall.SIGKILL) })

		if syscall.Kill(sleepPID, 0) == nil {
			t.Fatalf("stray sleep pid %d survived scope stop (scope=%s)", sleepPID, recordedScope)
		}
		if len(r.LeftRunning) == 0 {
			t.Fatalf("expected left_running to report stray sleep, got empty")
		}
		if _, statErr := os.Stat(scopeCgroupDir(slice, recordedScope)); !os.IsNotExist(statErr) {
			t.Fatalf("scope cgroup %s still exists after end: %v", recordedScope, statErr)
		}
	})

	t.Run("control PEERAGENT_SCOPE=off leaves sleep alive", func(t *testing.T) {
		t.Setenv(ScopeEnvVar, "off")
		pidFile := filepath.Join(t.TempDir(), "sleep.pid")
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		ctx, finish, err := WithMemoryGuard(ctx, MemoryGuardOptions{Slice: slice})
		if err != nil {
			t.Fatal(err)
		}
		script := fmt.Sprintf(`setsid sleep 600 </dev/null >/dev/null 2>&1 & echo $! > %q; sleep 0.1; exit 1`, pidFile)
		r, err := (OSRunner{}).Run(ctx, "/bin/sh", []string{"-c", script}, "", "")
		finish(&r)
		if err != nil || r.ExitCode != 1 {
			t.Fatalf("Run = %+v err=%v", r, err)
		}
		rawPID, err := os.ReadFile(pidFile)
		if err != nil {
			t.Fatal(err)
		}
		sleepPID, err := strconv.Atoi(strings.TrimSpace(string(rawPID)))
		if err != nil || sleepPID <= 1 {
			t.Fatalf("bad sleep pid %q", string(rawPID))
		}
		t.Cleanup(func() { _ = syscall.Kill(sleepPID, syscall.SIGKILL) })
		if err := syscall.Kill(sleepPID, 0); err != nil {
			t.Fatalf("control PEERAGENT_SCOPE=off killed sleep %d: %v", sleepPID, err)
		}
	})
}

func TestMemoryGuardSliceCeilingOOMKillOutcomeAndIsolation(t *testing.T) {
	requireSystemdUserBus(t)
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 unavailable")
	}
	before, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		t.Skip("no /proc/self/cgroup")
	}
	// 300 MB ceiling on the slice and NOT on each scope.
	slice := newTestSlice(t, "300M", "0")

	t.Run("agent survives OOM kill of 400 MB tool and exits 0", func(t *testing.T) {
		var oomNotified atomic.Int32
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		ctx, finish, err := WithMemoryGuard(ctx, MemoryGuardOptions{
			JobID: "oomok" + strconv.Itoa(os.Getpid()),
			Slice: slice,
			OnOOMKill: func(_ string, count int) {
				oomNotified.Store(int32(count))
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		script := `
cd "/sys/fs/cgroup$(cut -d: -f3 /proc/self/cgroup)" || exit 1
echo "props:$(cat memory.high):$(cat memory.max):$(cat memory.oom.group)"
python3 -c 'x=bytearray(400*1024*1024)'
rc=$?
echo "tool_rc=$rc"
exit 0`
		r, err := (OSRunner{}).Run(ctx, "/bin/sh", []string{"-c", script}, "", "")
		finish(&r)
		if err != nil {
			t.Fatalf("Run err=%v r=%+v", err, r)
		}
		if !strings.Contains(r.Stdout, "props:max:max:0") {
			t.Fatalf("expected no per-scope limits and OOMPolicy=continue (oom.group=0), got stdout=%q", r.Stdout)
		}
		if !strings.Contains(r.Stdout, "tool_rc=137") {
			t.Fatalf("expected tool OOM kill rc=137, got stdout=%q stderr=%q", r.Stdout, r.Stderr)
		}
		if r.ExitCode != 0 || r.Failure != "" {
			t.Fatalf("agent exiting 0 after tool OOM kill should succeed, got exit=%d failure=%q", r.ExitCode, r.Failure)
		}
		if r.Memory == nil || r.Memory.OOMKills != 1 {
			t.Fatalf("expected oom_kills=1, got memory=%+v", r.Memory)
		}
		if oomNotified.Load() < 1 {
			t.Fatalf("expected OnOOMKill callback to fire, got %d", oomNotified.Load())
		}
	})

	t.Run("agent exiting non-zero after OOM kill fails as memory_limit exit 137", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		ctx, finish, err := WithMemoryGuard(ctx, MemoryGuardOptions{
			JobID: "oomfail" + strconv.Itoa(os.Getpid()),
			Slice: slice,
		})
		if err != nil {
			t.Fatal(err)
		}
		script := `python3 -c 'x=bytearray(400*1024*1024)'; exit 1`
		r, err := (OSRunner{}).Run(ctx, "/bin/sh", []string{"-c", script}, "", "")
		finish(&r)
		if err != nil {
			t.Fatalf("Run err=%v r=%+v", err, r)
		}
		if r.Failure != FailureMemoryLimit || r.ExitCode != 137 || r.Memory == nil || r.Memory.OOMKills != 1 {
			t.Fatalf("want memory_limit exit 137 oom_kills=1, got %+v memory=%+v", r, r.Memory)
		}
	})

	t.Run("earlier attempt OOM kill never overwrites later attempt result", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		ctx, finish, err := WithMemoryGuard(ctx, MemoryGuardOptions{
			JobID: "oom111" + strconv.Itoa(os.Getpid()),
			Slice: slice,
		})
		if err != nil {
			t.Fatal(err)
		}
		r1, err := (OSRunner{}).Run(ctx, "/bin/sh", []string{"-c", `python3 -c 'x=bytearray(400*1024*1024)'; exit 1`}, "", "")
		if err != nil || r1.Memory == nil || r1.Memory.OOMKills != 1 {
			t.Fatalf("attempt 1 = %+v mem=%+v err=%v", r1, r1.Memory, err)
		}
		r2, err := (OSRunner{}).Run(ctx, "/bin/sh", []string{"-c", `echo clean; exit 0`}, "", "")
		finish(&r2)
		if err != nil || r2.ExitCode != 0 || r2.Failure != "" || r2.Memory == nil || r2.Memory.OOMKills != 0 {
			t.Fatalf("attempt 2 contaminated by attempt 1: %+v mem=%+v err=%v", r2, r2.Memory, err)
		}
	})

	after, err := os.ReadFile("/proc/self/cgroup")
	if err != nil || string(before) != string(after) {
		t.Fatalf("worker cgroup changed: before=%q after=%q err=%v", before, after, err)
	}
}

func TestInteractiveMemoryGuardNoPerScopeLimits(t *testing.T) {
	requireSystemdUserBus(t)
	slice := newTestSlice(t, "512M", "0")
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	ctx, finish, err := WithMemoryGuard(ctx, MemoryGuardOptions{
		JobID: "interact" + strconv.Itoa(os.Getpid()),
		Slice: slice,
	})
	if err != nil {
		t.Fatal(err)
	}
	p, err := StartInteractive(ctx, InteractiveOptions{Name: "/bin/sh", Args: []string{"-c", `
 read line
 echo "$line"
 cd "/sys/fs/cgroup$(cut -d: -f3 /proc/self/cgroup)" || exit 1
 cat memory.high memory.max memory.oom.group`}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(p.ScopeUnit(), "-1.scope") {
		t.Fatalf("ScopeUnit = %q", p.ScopeUnit())
	}
	p.Read(func([]byte) {})
	if err := p.Send([]byte("hello")); err != nil {
		t.Error(err)
	}
	code, err := p.Finish(ctx, 5*time.Second)
	var r Result
	r.ExitCode = code
	p.ApplyScopeResult(&r)
	finish(&r)
	if err != nil || code != 0 || strings.TrimSpace(p.Stdout()) != "hello\nmax\nmax\n0" || r.Failure != "" || r.Memory == nil || r.Memory.OOMKills != 0 {
		t.Fatalf("code=%d err=%v output=%q stderr=%q res=%+v mem=%+v", code, err, p.Stdout(), p.Stderr(), r, r.Memory)
	}
}

func TestDefaultSliceLimitsAppliedOnlyWhenUnset(t *testing.T) {
	requireSystemdUserBus(t)
	control, err := exec.LookPath("systemctl")
	if err != nil {
		t.Skip("systemctl unavailable")
	}

	// Throwaway slice with no ceiling set: worker applies runtime default formula.
	unsetSlice := fmt.Sprintf("peeragentunset%d%s.slice", os.Getpid(), strings.ToLower(rand.Text())[:6])
	t.Cleanup(func() {
		_ = exec.Command("systemctl", "--user", "stop", unsetSlice).Run()
		dropin := filepath.Join(fmt.Sprintf("/run/user/%d/systemd/user.control", os.Getuid()), unsetSlice+".d")
		_ = os.RemoveAll(dropin)
		_ = exec.Command("systemctl", "--user", "daemon-reload").Run()
	})
	wantMax, wantSwap, ok := defaultSliceMemoryLimits()
	if !ok {
		t.Skip("could not read /proc/meminfo")
	}
	gotMax, gotSwap := ensureSliceMemoryLimits(t.Context(), control, unsetSlice)
	// systemd rounds memory limits to page boundaries (4096 bytes).
	diff := func(a, b uint64) uint64 {
		if a > b {
			return a - b
		}
		return b - a
	}
	if diff(gotMax, wantMax) > 1<<20 || diff(gotSwap, wantSwap) > 1<<20 {
		t.Fatalf("unset slice limits got max=%d swap=%d, want ~max=%d ~swap=%d", gotMax, gotSwap, wantMax, wantSwap)
	}

	// Throwaway slice with an explicit 300M ceiling: never changed.
	presetSlice := newTestSlice(t, "300M", "0")
	beforeMax := readSlicePropertyBytes(t.Context(), control, presetSlice, "MemoryMax")
	afterMax, _ := ensureSliceMemoryLimits(t.Context(), control, presetSlice)
	if beforeMax == 0 || afterMax != beforeMax {
		t.Fatalf("preset slice ceiling changed: before=%d after=%d", beforeMax, afterMax)
	}
}

func TestScopeUnitNameInnermostSystemdUnit(t *testing.T) {
	cases := []struct {
		raw  string
		want string
	}{
		{raw: "/user.slice/user-1000.slice/user@1000.service/peeragent.slice/peeragent-abc-1.scope", want: "peeragent-abc-1.scope"},
		{raw: "/user.slice/user-1000.slice/user@1000.service/peeragent.slice/peeragent-abc-1.scope/nested/child", want: "peeragent-abc-1.scope"},
		{raw: "/user.slice/user-1000.slice/user@1000.service/app.slice/peeragent-agy-pool.service/worker", want: "peeragent-agy-pool.service"},
		{raw: "/user.slice/user-1000.slice/user@1000.service/peeragent.slice/sub", want: "peeragent.slice"},
		{raw: "heavyclients.slice/heavy-client-xyz.scope", want: "heavy-client-xyz.scope"},
		{raw: "heavy-client-xyz.scope", want: "heavy-client-xyz.scope"},
		{raw: "peeragent-agy-pool.service", want: "peeragent-agy-pool.service"},
		{raw: "peeragent.slice", want: "peeragent.slice"},
		{raw: "/", want: ""},
		{raw: "/custom/non-unit/sub", want: ""},
		{raw: ".scope", want: ""},
		{raw: "", want: ""},
	}
	for _, tc := range cases {
		if got := ScopeUnitName(tc.raw); got != tc.want {
			t.Errorf("ScopeUnitName(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}
}
