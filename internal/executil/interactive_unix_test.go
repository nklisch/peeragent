//go:build linux || darwin

package executil

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func startShell(t *testing.T, script string) *Interactive {
	t.Helper()
	p, err := StartInteractive(context.Background(), InteractiveOptions{Name: "/bin/sh", Args: []string{"-c", script}, CWD: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func gone(pid int) bool {
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if syscall.Kill(pid, 0) == syscall.ESRCH {
			return true
		}
		time.Sleep(20 * time.Millisecond)
	}
	return false
}

// A target that ignores its input ending is stopped as soon as the caller's
// context ends, not after the grace.
func TestFinishStopsAtTheContextsEnd(t *testing.T) {
	p := startShell(t, "exec sleep 60")
	p.Read(nil)
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)
	started := time.Now()
	if _, err := p.Finish(ctx, time.Minute); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(started); took > 3*time.Second {
		t.Fatalf("Finish took %s", took)
	}
	// Once reaped, a stop signals nothing.
	if err := p.Stop(); err != nil {
		t.Fatal(err)
	}
}

// A target that exits cleanly takes what it left running with it, and a
// descendant holding its output cannot hold Finish.
func TestFinishEndsWhatTheTargetLeft(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "child")
	p := startShell(t, "sleep 60 & echo $! > "+pidFile+"; read line; exit 0")
	p.Read(nil)
	var child int
	for deadline := time.Now().Add(2 * time.Second); child == 0 && time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		data, _ := os.ReadFile(pidFile)
		child, _ = strconv.Atoi(strings.TrimSpace(string(data)))
	}
	if child == 0 {
		t.Fatal("no child")
	}
	started := time.Now()
	if code, err := p.Finish(context.Background(), 10*time.Second); err != nil || code != 0 {
		t.Fatalf("exit %d: %v", code, err)
	}
	if took := time.Since(started); took > 3*time.Second || !gone(child) {
		t.Fatalf("Finish took %s; child gone %v", took, gone(child))
	}
}

// Writes never block the caller, even when the target reads nothing; Finish
// still ends it.
func TestSendNeverBlocks(t *testing.T) {
	p := startShell(t, "exec sleep 60")
	p.Read(nil)
	line := []byte(strings.Repeat("x", 1<<20))
	started := time.Now()
	for range 8 {
		if err := p.Send(line); err != nil {
			t.Fatal(err)
		}
	}
	if took := time.Since(started); took > time.Second {
		t.Fatalf("Send blocked for %s", took)
	}
	if _, err := p.Finish(context.Background(), 200*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	select {
	case <-p.Gone():
	default:
		t.Fatal("Gone not closed after Finish")
	}
}
