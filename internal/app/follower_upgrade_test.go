package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nklisch/peeragent/internal/jobs"
)

func TestFollowerExecutablePrefersStableLinkAndCurrentSibling(t *testing.T) {
	root := t.TempDir()
	v1Dir := filepath.Join(root, "releases", "rev1")
	v2Dir := filepath.Join(root, "releases", "rev2")
	for _, dir := range []string{v1Dir, v2Dir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	v1Bin := filepath.Join(v1Dir, "peeragent")
	v2Bin := filepath.Join(v2Dir, "peeragent")
	if err := os.WriteFile(v1Bin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(v2Bin, []byte("#!/bin/sh\n# v2\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	currentLink := filepath.Join(root, "current")
	if err := os.Symlink(filepath.Join("releases", "rev1"), currentLink); err != nil {
		t.Fatal(err)
	}
	currentBin := filepath.Join(currentLink, "peeragent")

	// Invoked through current/peeragent -> keeps current/peeragent.
	if got := FollowerExecutable(currentBin, v1Bin); got != currentBin {
		t.Fatalf("FollowerExecutable(current, v1) = %q, want %q", got, currentBin)
	}
	// Invoked directly as releases/rev1/peeragent -> resolves sibling current/peeragent.
	if got := FollowerExecutable(v1Bin, v1Bin); got != currentBin {
		t.Fatalf("FollowerExecutable(v1, v1) = %q, want %q", got, currentBin)
	}
	// Plain standalone binary outside releases/ -> unchanged.
	plain := filepath.Join(root, "standalone")
	if err := os.WriteFile(plain, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := FollowerExecutable(plain, plain); got != plain {
		t.Fatalf("FollowerExecutable(plain, plain) = %q, want %q", got, plain)
	}
}

func TestFollowerUpgradeDetectsSwitchAndHandsOffWithoutClaiming(t *testing.T) {
	root := t.TempDir()
	v1Dir := filepath.Join(root, "releases", "rev1")
	v2Dir := filepath.Join(root, "releases", "rev2")
	for _, dir := range []string{v1Dir, v2Dir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	v1Bin := filepath.Join(v1Dir, "peeragent")
	v2Bin := filepath.Join(v2Dir, "peeragent")
	if err := os.WriteFile(v1Bin, []byte("v1"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(v2Bin, []byte("v2"), 0o755); err != nil {
		t.Fatal(err)
	}
	currentLink := filepath.Join(root, "current")
	if err := os.Symlink(filepath.Join("releases", "rev1"), currentLink); err != nil {
		t.Fatal(err)
	}
	currentBin := filepath.Join(currentLink, "peeragent")

	upgrader := newFollowerUpgradeFor(currentBin, v1Bin)
	if upgrader == nil || upgrader.Needed() {
		t.Fatalf("expected no upgrade needed initially: %+v", upgrader)
	}

	// Atomically flip current -> releases/rev2.
	tmpLink := filepath.Join(root, "current.tmp")
	if err := os.Symlink(filepath.Join("releases", "rev2"), tmpLink); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmpLink, currentLink); err != nil {
		t.Fatal(err)
	}
	if target, ok := upgrader.Target(); !ok || target != currentBin {
		t.Fatalf("Target after flip = (%q, %v), want (%q, true)", target, ok, currentBin)
	}

	// Follow returns ErrFollowerUpgrade between wait slices without claiming
	// resume.json or writing given-up-told.
	heavyDir := fakeHeavy(t)
	writeFakeMarker(t, heavyDir, "held-601", "")
	writeFakeMarker(t, heavyDir, "held-602", "")
	followInterval, upgradeCheckInterval = 20*time.Millisecond, 20*time.Millisecond
	t.Cleanup(func() { followInterval, upgradeCheckInterval = 2*time.Second, 10*time.Second })

	cwd := t.TempDir()
	parked := suspendedTurnWithHandles(t, cwd, []string{"601", "602"}, nil, false)
	launcher := &finishingLauncher{}
	service := NewService(Options{Launcher: launcher, Executable: func() (string, error) { return "fake", nil }})

	var flip atomic.Bool
	go func() {
		time.Sleep(80 * time.Millisecond)
		flip.Store(true)
	}()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, _, err := service.Follow(ctx, WaitRequest{
		JobID:         parked.ID,
		CWD:           cwd,
		ShouldUpgrade: flip.Load,
	})
	if !errors.Is(err, ErrFollowerUpgrade) {
		t.Fatalf("Follow err = %v, want ErrFollowerUpgrade", err)
	}
	store := jobs.NewStore(cwd)
	if claim, err := store.ReadResumeClaim(parked.ID); err != nil || claim != nil {
		t.Fatalf("Follow claimed resume during upgrade: claim=%+v err=%v", claim, err)
	}
	if launcher.count() != 0 {
		t.Fatalf("Follow launched %d resume(s) during upgrade", launcher.count())
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(parked.LogPath), "given-up-told")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Follow wrote given-up-told on upgrade handoff: %v", err)
	}
	// A second follower (the new release) takes over and wakes the turn once when 601 fails.
	writeFakeMarker(t, heavyDir, "failed-601", "1\nnew release caught failure\n")
	res, code, err := service.Follow(ctx, WaitRequest{JobID: parked.ID, CWD: cwd})
	if err != nil || code != WaitExitFinished || launcher.count() != 1 {
		t.Fatalf("new release follow: code=%d count=%d err=%v", code, launcher.count(), err)
	}
	if res.TurnEnd == nil || res.TurnEnd.Kind != jobs.TurnFinished {
		t.Fatalf("unexpected handoff: %+v", res.TurnEnd)
	}
}
