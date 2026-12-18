package executil

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func TestMemoryGuardUnavailable(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	_, finish := WithMemoryGuard(t.Context())
	var r Result
	finish(&r)
	if !strings.Contains(r.MemoryGuard, "without memory limits") {
		t.Fatal(r.MemoryGuard)
	}
}

func TestMemoryGuardScope(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 unavailable")
	}
	before, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		t.Skip("no cgroup")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	// Keep high at max so reclaim throttling doesn't delay the kill.
	ctx, finish := withMemoryLimits(ctx, memoryLimits{"64M", "64M", "0"})
	if ctx.Value(memoryKey{}) == nil {
		t.Skip("no systemd user scope")
	}
	r, err := (OSRunner{}).Run(ctx, "/bin/sh", []string{"-c", `cat /proc/self/cgroup
 python3 -c 'x=bytearray(100000000)'
 echo survived`}, "", "")
	finish(&r)
	if err != nil || !strings.Contains(r.Stdout, "/peeragent-") || strings.Contains(r.Stdout, "survived") || r.Failure != "memory_limit" || !strings.Contains(r.RawStderr, "route builds through heavy") {
		t.Fatalf("%+v %v", r, err)
	}
	after, err := os.ReadFile("/proc/self/cgroup")
	if err != nil || string(before) != string(after) {
		t.Fatal("worker cgroup changed", err)
	}
}

func TestInteractiveMemoryGuard(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	ctx, finish := WithMemoryGuard(ctx)
	if ctx.Value(memoryKey{}) == nil {
		t.Skip("no systemd user scope")
	}
	p, err := StartInteractive(ctx, InteractiveOptions{Name: "/bin/sh", Args: []string{"-c", `
 read line
 echo "$line"
 cd "/sys/fs/cgroup$(cut -d: -f3 /proc/self/cgroup)" || exit 1
 cat memory.high memory.max memory.swap.max memory.oom.group`}})
	if err != nil {
		t.Fatal(err)
	}
	p.Read(func([]byte) {})
	if err := p.Send([]byte("hello")); err != nil {
		t.Error(err)
	}
	code, err := p.Finish(ctx, 5*time.Second)
	var r Result
	finish(&r)
	if err != nil || code != 0 || strings.TrimSpace(p.Stdout()) != "hello\n6442450944\n8589934592\n1073741824\n1" || r.Failure != "" {
		t.Fatalf("code=%d err=%v output=%q stderr=%q", code, err, p.Stdout(), p.Stderr())
	}
}
