package app

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/nklisch/peeragent/internal/jobs"
	"github.com/nklisch/peeragent/internal/result"
)

// A canceled parked turn never starts again: not by the follower waiting on
// it when its heavy job ends, nor by a later one. Its session stays usable.
func TestCancelClosesAParkedTurn(t *testing.T) {
	heavyDir := fakeHeavy(t)
	followInterval = 20 * time.Millisecond
	t.Cleanup(func() { followInterval = 2 * time.Second })
	launcher := &finishingLauncher{}
	service := NewService(Options{Launcher: launcher, Executable: func() (string, error) { return "fake", nil }})
	cwd := t.TempDir()
	parked := suspendedTurn(t, service, cwd)
	// From here heavy's wait lasts, as for a long build.
	if runtime.GOOS == "windows" {
		t.Skip("the waiting client is a shell script")
	}
	client := filepath.Join(heavyDir, "heavy")
	if err := os.Remove(client); err != nil { // the old one may still run
		t.Fatal(err)
	}
	if err := os.WriteFile(client, []byte("#!/bin/sh\nexec sleep 60\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	type end struct {
		res  result.Result
		code int
		err  error
	}
	follow := func() end {
		res, code, err := service.Follow(t.Context(), WaitRequest{JobID: parked.ID, CWD: cwd})
		return end{res, code, err}
	}
	waiting := make(chan end, 1)
	go func() { waiting <- follow() }()
	time.Sleep(100 * time.Millisecond)
	res, err := service.CancelJob(t.Context(), JobRequest{CWD: cwd, JobID: parked.ID, Reason: "given to another builder"})
	if err != nil || res.Status != result.StatusCancelled || !strings.Contains(res.Summary, "given to another builder") {
		t.Fatalf("cancel %s %s %v", res.Status, res.Summary, err)
	}
	for _, got := range []end{<-waiting, follow()} {
		if got.err != nil || got.code != WaitExitStopped || got.res.TurnEnd == nil || got.res.TurnEnd.Kind != jobs.TurnCanceled || got.res.TurnEnd.Reason != "given to another builder" {
			t.Fatalf("follower exit %d %v, end %#v", got.code, got.err, got.res.TurnEnd)
		}
	}
	statuses, err := service.JobStatuses(t.Context(), []JobRequest{{CWD: cwd, JobID: parked.ID}})
	if err != nil || statuses[0].Status != result.StatusCancelled {
		t.Fatalf("status %v %v", statuses, err)
	}
	if data, err := jobs.ReadArchivedResult(parked.ID); err != nil || !strings.Contains(string(data), `"cancelled"`) {
		t.Fatalf("archived result still says otherwise: %v", err)
	}
	open, err := service.OpenContinuations(t.Context())
	if err != nil || len(open) != 0 || launcher.count() != 0 {
		t.Fatalf("open %d, %d turns started, %v", len(open), launcher.count(), err)
	}
	// A follower of an older release reads only the claim: it is taken.
	if claim, err := jobs.NewStore(cwd).ReadResumeClaim(parked.ID); err != nil || claim == nil || claim.Failed == "" {
		t.Fatalf("claim %#v %v", claim, err)
	}
}

func TestCancelOfAResumedTurnNamesTheRunningOne(t *testing.T) {
	heavyDir := fakeHeavy(t)
	followInterval = 20 * time.Millisecond
	t.Cleanup(func() { followInterval = 2 * time.Second })
	launcher := &finishingLauncher{}
	service := NewService(Options{Launcher: launcher, Executable: func() (string, error) { return "fake", nil }})
	cwd := t.TempDir()
	parked := suspendedTurn(t, service, cwd)
	if err := os.WriteFile(filepath.Join(heavyDir, "ended-123"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := service.Follow(t.Context(), WaitRequest{JobID: parked.ID, CWD: cwd}); err != nil {
		t.Fatal(err)
	}
	next := launcher.started[0]
	if _, err := service.CancelJob(t.Context(), JobRequest{CWD: cwd, JobID: parked.ID}); err == nil || !strings.Contains(err.Error(), next.ID) || !strings.Contains(err.Error(), "ended") {
		t.Fatalf("cancel after the end: %v", err)
	}
	store := jobs.NewStore(cwd)
	running, err := store.Load(next.ID)
	if err != nil {
		t.Fatal(err)
	}
	running.Status, running.TurnEnd = jobs.StatusRunning, nil
	if err := store.Save(running); err != nil {
		t.Fatal(err)
	}
	if _, err := service.CancelJob(t.Context(), JobRequest{CWD: cwd, JobID: parked.ID}); err == nil || !strings.Contains(err.Error(), "peeragent --cancel "+next.ID) {
		t.Fatalf("cancel while it runs: %v", err)
	}
}
