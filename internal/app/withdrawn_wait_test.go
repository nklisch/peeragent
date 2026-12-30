package app

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nklisch/peeragent/internal/jobs"
)

// withdrawWait closes a wait as its writer does: the reason into the result,
// then the state into wait.json.
func withdrawWait(t *testing.T, dir, why string) {
	t.Helper()
	writeWaitResult(t, dir, "1", "withdrawn", why)
	data, err := json.Marshal(map[string]any{"revision": 1, "state": "withdrawn"})
	if err != nil {
		t.Fatal(err)
	}
	if err := jobs.AtomicWriteFile(filepath.Join(dir, "wait.json"), data, 0o644); err != nil {
		t.Fatal(err)
	}
}

// A builder parked on the landing of its first piece and on a filed program. It
// withdrew the first wait, since the landing was through, and the follower took
// that for an error and left: the filed program would have woken nobody.
func TestAWithdrawnWaitStopsCountingAndTheRestGoOn(t *testing.T) {
	followInterval = 10 * time.Millisecond
	t.Cleanup(func() { followInterval = 2 * time.Second })
	const landed = "land-piece1 is through"
	for _, tc := range []struct {
		name   string
		before func(t *testing.T, landing, filed string) // until the follower looks
		while  func(t *testing.T, landing, filed string) // while it follows; the turn stays parked
		last   func(t *testing.T, landing, filed string)
		want   []string
	}{
		{
			name:   "withdrawn before the turn ended",
			before: func(t *testing.T, landing, _ string) { withdrawWait(t, landing, landed) },
			last:   func(t *testing.T, _, filed string) { writeWaitResult(t, filed, "1", "true", "filed at 686b04a") },
			want:   []string{"no longer counts", landed, "filed at 686b04a"},
		},
		{
			name:  "withdrawn while it is followed",
			while: func(t *testing.T, landing, _ string) { withdrawWait(t, landing, landed) },
			last:  func(t *testing.T, _, filed string) { writeWaitResult(t, filed, "1", "true", "filed at 686b04a") },
			want:  []string{"no longer counts", landed, "filed at 686b04a"},
		},
		{
			name:  "the last one is withdrawn",
			while: func(t *testing.T, landing, _ string) { withdrawWait(t, landing, landed) },
			last:  func(t *testing.T, _, filed string) { withdrawWait(t, filed, "not needed") },
			want:  []string{landed, "not needed", "nothing is left to wait for"},
		},
		{
			name: "one cannot be read",
			last: func(t *testing.T, landing, _ string) {
				if err := os.RemoveAll(landing); err != nil {
					t.Fatal(err)
				}
			},
			want: []string{"can't be followed", "still waiting", "park on it again"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cwd := t.TempDir()
			landing, filed := filepath.Join(cwd, "waits", "land-piece1"), filepath.Join(cwd, "waits", "roofs-voxels-filed")
			writeWaitSpec(t, landing, 1)
			writeWaitSpec(t, filed, 1)
			parked := suspendedTurnWithHandles(t, cwd, []string{"wait:" + landing, "wait:" + filed}, nil, false)
			if tc.before != nil {
				tc.before(t, landing, filed)
			}
			launcher := &finishingLauncher{}
			service := NewService(Options{Launcher: launcher, Executable: func() (string, error) { return "fake", nil }})
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			type ending struct {
				id   string
				code int
				err  error
			}
			done := make(chan ending, 1)
			go func() {
				res, code, err := service.Follow(ctx, WaitRequest{JobID: parked.ID, CWD: cwd})
				done <- ending{res.Metadata.JobID, code, err}
			}()
			waitFor(t, func() bool { return len(jobs.FollowersIn(filepath.Dir(parked.LogPath))) > 0 })
			if tc.while != nil {
				tc.while(t, landing, filed)
			}
			select {
			case got := <-done:
				t.Fatalf("it ended while a wait still counted: %+v, %d started", got, launcher.count())
			case <-time.After(150 * time.Millisecond):
			}
			tc.last(t, landing, filed)
			got := <-done
			if got.err != nil || got.code != WaitExitFinished || launcher.count() != 1 {
				t.Fatalf("follow = %+v, %d started", got, launcher.count())
			}
			prompt, err := jobs.NewStore(cwd).ReadPrompt(got.id)
			if err != nil {
				t.Fatal(err)
			}
			for _, want := range tc.want {
				if !strings.Contains(prompt, want) {
					t.Errorf("the woken turn does not hear %q:\n%s", want, prompt)
				}
			}
		})
	}
}

// Where a parked session cannot be resumed at all, its launcher hears it once.
func TestALauncherHearsOnceThatAParkedTurnIsFollowedNoLonger(t *testing.T) {
	home := t.TempDir()
	parent, err := jobs.NewStore(home).Create(home, jobs.ExecSpec{Agent: "codex"}, "parent")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("PEERAGENT_JOB_ID", parent.ID)
	t.Setenv("PEERAGENT_JOB_DIR", filepath.Dir(parent.LogPath))
	cwd := t.TempDir()
	wait := filepath.Join(home, "answer")
	writeWaitSpec(t, wait, 1)
	parked := suspendedTurnWithHandles(t, cwd, []string{"wait:" + wait}, nil, false)
	store := jobs.NewStore(cwd)
	if err := store.WithJobLock(parked.ID, func() error {
		job, err := store.Load(parked.ID)
		if err != nil {
			return err
		}
		job.AgentSession, job.Spec.Resume = "", ""
		return store.Save(job)
	}); err != nil {
		t.Fatal(err)
	}
	service := NewService(Options{Launcher: &finishingLauncher{}})
	for range 2 {
		if _, code, err := service.Follow(t.Context(), WaitRequest{JobID: parked.ID, CWD: cwd}); code != WaitExitRefused || err == nil {
			t.Fatalf("premise: the turn can be resumed: %d %v", code, err)
		}
	}
	mailbox, err := jobs.NewStore(home).Mailbox(parent.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(mailbox.Inbox) != 1 || !strings.Contains(mailbox.Inbox[0].Text, "no agent session") || !strings.Contains(mailbox.Inbox[0].Text, "will not wake by itself") {
		t.Fatalf("told: %+v", mailbox.Inbox)
	}
}
