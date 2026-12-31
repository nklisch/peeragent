package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/nklisch/peeragent/internal/input"
	"github.com/nklisch/peeragent/internal/jobs"
	"github.com/nklisch/peeragent/internal/result"
)

// A turn that owes a report, or that parked, ended no hand-off, whether its record folder is still there or not.
func TestAKeptResultWithoutItsRecordFolderIsNoHandOffWhereSomethingWasMissing(t *testing.T) {
	fakeHeavy(t)
	service := NewService(Options{Launcher: &fakeLauncher{}, Executable: func() (string, error) { return "fake", nil }})
	for _, each := range []struct {
		name, returns string
		sealed        *jobs.TurnEnd
		code          int
	}{
		{"nothing was owed", "", nil, WaitExitFinished},
		{"a report was owed", "handoff", nil, WaitExitStopped},
		{"it had parked", "", &jobs.TurnEnd{Kind: jobs.TurnSuspended, WaitSet: &jobs.WaitSet{Mode: jobs.WaitAll}}, WaitExitStopped},
	} {
		cwd := isolatedRoot(t)
		self := jobs.SelfIdentity()
		job := runningJob(t, cwd, &self, nil)
		job.Spec.Returns = each.returns
		if err := os.RemoveAll(filepath.Dir(job.LogPath)); err != nil {
			t.Fatal(err)
		}
		res := result.Result{Status: result.StatusSuccess, Summary: "done", TurnEnd: each.sealed, ChangedFiles: []string{},
			Verification: []result.Verification{}, Metadata: result.Metadata{JobID: job.ID, CWD: cwd}}
		if err := keepRemovedJobResult(job, res); err != nil {
			t.Fatal(err)
		}
		if _, code, err := service.Follow(t.Context(), WaitRequest{JobID: job.ID, CWD: cwd}); err != nil || code != each.code {
			t.Errorf("%s: exit %d %v, want %d", each.name, code, err, each.code)
		}
	}
}

// Its id is known before its record is complete, so a job can be canceled while Git is asked for its branch.
func TestAJobCanceledWhileItsLaunchAsksGitNeverStarts(t *testing.T) {
	cwd := t.TempDir()
	id, err := jobs.NewJobID()
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	reached := filepath.Join(bin, "reached")
	goOn := filepath.Join(bin, "go-on")
	// It outlives a test that is stopped halfway: with its folder gone the word to go on can never come.
	script := "#!/bin/sh\ntouch " + reached + "\nwhile [ -e " + reached + " ] && [ ! -e " + goOn + " ]; do sleep 0.02; done\nexit 1\n"
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	launcher := &finishingLauncher{}
	service := NewService(Options{Launcher: launcher, Executable: func() (string, error) { return "fake", nil }})
	delegation := normalizedDelegation(t, input.Delegation{Agent: "codex", Model: "astra", CWD: cwd, TaskText: "work"})
	delegation.JobID = id
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	done := make(chan result.Result, 1)
	go func() {
		res, _ := service.Launch(context.Background(), delegation)
		done <- res
	}()
	store := jobs.NewStore(cwd)
	waitFor(t, func() bool {
		_, asked := os.Stat(reached)
		_, loaded := store.Load(id)
		return asked == nil && loaded == nil
	})
	if err := store.WithJobLock(id, func() error {
		job, err := store.Load(id)
		if err != nil {
			return err
		}
		job.Status = jobs.StatusCancelled
		return store.Save(job)
	}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(goOn, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	<-done
	if job, err := store.Load(id); err != nil || job.Status != jobs.StatusCancelled || launcher.count() != 0 {
		t.Fatalf("after the cancel: status %s %v, %d started", job.Status, err, launcher.count())
	}
}

// A job added to a parked turn's wait set counts for a follower that already waits.
func TestAFollowerWaitsForAJobAddedToTheParkedTurn(t *testing.T) {
	dir := fakeHeavy(t)
	for _, h := range []string{"held-123", "held-124"} {
		if err := os.WriteFile(filepath.Join(dir, h), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	followInterval = 20 * time.Millisecond
	t.Cleanup(func() { followInterval = 2 * time.Second })
	launcher := &finishingLauncher{}
	service := NewService(Options{Launcher: launcher, Executable: func() (string, error) { return "fake", nil }})
	cwd := t.TempDir()
	parked := suspendedTurn(t, service, cwd)
	done := make(chan int, 1)
	go func() {
		_, code, _ := service.Follow(context.Background(), WaitRequest{JobID: parked.ID, CWD: cwd})
		done <- code
	}()
	store := jobs.NewStore(cwd)
	waitFor(t, func() bool { return len(jobs.FollowersIn(filepath.Dir(parked.LogPath))) > 0 })
	if _, err := service.Park(context.Background(), ParkRequest{Store: store, JobID: parked.ID, Follower: true, Handles: []string{"#124"}}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "ended-123"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	select {
	case code := <-done:
		t.Fatalf("resumed with job 124 still running (exit %d)", code)
	case <-time.After(3 * time.Second): // A follower looks at its jobs once a second.
	}
	if err := os.WriteFile(filepath.Join(dir, "ended-124"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if code := <-done; code != WaitExitFinished || launcher.count() != 1 {
		t.Fatalf("exit %d, %d started", code, launcher.count())
	}
}

// The set is compared once more under the lock that claims the resume.
func TestAResumeIsNotClaimedForAnOldWaitSet(t *testing.T) {
	fakeHeavy(t)
	launcher := &finishingLauncher{}
	service := NewService(Options{Launcher: launcher, Executable: func() (string, error) { return "fake", nil }})
	cwd := t.TempDir()
	parked := suspendedTurn(t, service, cwd)
	store := jobs.NewStore(cwd)
	if _, err := service.Park(context.Background(), ParkRequest{Store: store, JobID: parked.ID, Follower: true, Handles: []string{"#124"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := service.resumeTurn(context.Background(), store, parked, parked.Session(), cwd, false, "go on"); !errors.Is(err, errWaitSetChanged) || launcher.count() != 0 {
		t.Fatalf("resumed for the old set: %v, %d started", err, launcher.count())
	}
}

// An account its caller named is kept through a park.
func TestAResumedTurnKeepsTheAccountItsCallerNamed(t *testing.T) {
	launched := ""
	for _, pinned := range []string{"", "work"} {
		launched = resumeDelegation(jobs.Job{ID: "a", CWD: "/w", Spec: jobs.ExecSpec{Agent: "codex", Account: pinned}}, jobs.ResumeClaim{Job: "b", CWD: "/w"}, "go on").Account
		if launched != pinned {
			t.Errorf("account %q, want %q", launched, pinned)
		}
	}
}

func waitFor(t *testing.T, ready func() bool) {
	t.Helper()
	for end := time.Now().Add(20 * time.Second); !ready(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("it never came")
		}
	}
}
