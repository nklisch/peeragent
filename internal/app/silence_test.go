//go:build linux

package app

import (
	"context"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/nklisch/peeragent/internal/executil"
	"github.com/nklisch/peeragent/internal/jobs"
)

// A turn that hangs in a command is told to its launcher once, with the
// command, however many followers it has; an event starts a new stretch.
func TestASilentTurnIsToldToItsLauncherOnce(t *testing.T) {
	followInterval, silentLook, silentAfter = 10*time.Millisecond, 10*time.Millisecond, 300*time.Millisecond
	t.Cleanup(func() { followInterval, silentLook, silentAfter = 2*time.Second, time.Minute, time.Hour })
	cwd := t.TempDir()
	store := jobs.NewStore(cwd)
	parent, err := store.Create(cwd, jobs.ExecSpec{Agent: "codex"}, "parent")
	if err != nil {
		t.Fatal(err)
	}
	child, err := store.Create(cwd, jobs.ExecSpec{Agent: "claude"}, "child")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("PEERAGENT_JOB_ID", parent.ID)
	t.Setenv("PEERAGENT_JOB_DIR", filepath.Dir(parent.LogPath))
	if err := recordLauncher(child); err != nil {
		t.Fatal(err)
	}
	if child, err = store.Load(child.ID); err != nil {
		t.Fatal(err)
	}
	event := func(name string) {
		if err := RecordJobProgress(store, child.ID, executil.Progress{Event: name}); err != nil {
			t.Fatal(err)
		}
	}
	event("item.started")
	// A worker of its own: what other tests of this program left running is no command of the turn.
	worker := exec.Command("sh", "-c", "sleep 86399; :")
	worker.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := worker.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = syscall.Kill(-worker.Process.Pid, syscall.SIGKILL); _ = worker.Wait() })
	if child, err = store.Load(child.ID); err != nil {
		t.Fatal(err)
	}
	child.Worker = &jobs.ProcessIdentity{PID: worker.Process.Pid}
	if err := store.Save(child); err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	service := NewService(Options{})
	for range 3 {
		go func() { _, _, _ = service.Follow(ctx, WaitRequest{JobID: child.ID, CWD: cwd}) }()
	}
	told := func() []string {
		mailbox, err := store.Mailbox(parent.ID)
		if err != nil {
			t.Fatal(err)
		}
		var texts []string
		for _, message := range mailbox.Inbox {
			texts = append(texts, message.Text)
		}
		return texts
	}
	until := func(count int) []string {
		deadline := time.Now().Add(20 * time.Second)
		for time.Now().Before(deadline) && len(told()) < count {
			time.Sleep(20 * time.Millisecond)
		}
		time.Sleep(200 * time.Millisecond) // for a second follower to repeat it
		return told()
	}
	first := until(1)
	if len(first) != 1 || !strings.Contains(first[0], "sleep 86399") || !strings.Contains(first[0], child.ID) {
		t.Fatalf("told %q", first)
	}
	event("item.completed")
	if again := until(2); len(again) != 2 {
		t.Fatalf("a new silent stretch was told %d times in all, not 2: %q", len(again), again)
	}
}
