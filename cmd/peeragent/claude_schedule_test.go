package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nklisch/peeragent/internal/codexpool"
	"github.com/nklisch/peeragent/internal/testsupport/fakecodex"
)

func TestGatewayScheduledReset(t *testing.T) {
	if os.Getenv("TEST_RESET_CHECKER") == "1" {
		if os.Getenv("FAKE_CODEX_RECORD") == "" || os.Getenv(codexpool.RootEnv) == "" {
			t.Fatal("missing fake pool")
		}
		err := serveGateway(t.Context(), func(ctx context.Context) error {
			store, err := codexpool.Open()
			if err != nil {
				return err
			}
			for {
				cfg, _, err := store.Load()
				if err != nil || len(cfg.Accounts[0].ScheduledResets) == 0 {
					return err
				}
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(20 * time.Millisecond):
				}
			}
		})
		if err != nil {
			t.Fatal(err)
		}
		return
	}

	fakecodex.Install(t)
	root := t.TempDir()
	t.Setenv(codexpool.RootEnv, root)
	store := codexpool.Store{Root: root}
	if _, err := store.Add(t.Context(), codexpool.SignInIO{}, codexpool.AddOptions{Name: "blue"}); err != nil {
		t.Fatal(err)
	}
	if err := store.ScheduleReset("blue", "rc_2", true, time.Time{}); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if err := store.Update(now, func(cfg *codexpool.Config, _ *codexpool.State) ([]codexpool.Event, error) {
		plans := cfg.Accounts[0].ScheduledResets
		plan := plans["rc_2"]
		plan.At = now.Add(-time.Minute)
		plans["rc_2"] = plan
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}

	// Two independent service processes start after the deadline, with no page.
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	var checks []*exec.Cmd
	for range 2 {
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestGatewayScheduledReset$")
		cmd.Env = append(os.Environ(), "TEST_RESET_CHECKER=1")
		cmd.Stderr = os.Stderr
		cmd.Stdout = os.Stdout
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		checks = append(checks, cmd)
	}
	for _, cmd := range checks {
		if err := cmd.Wait(); err != nil {
			t.Error(err)
		}
	}
	calls, err := os.ReadFile(filepath.Join(store.AccountDir("blue"), "fake-reset-calls"))
	if err != nil || string(calls) != "rc_2\n" {
		t.Fatalf("expected one claim, got %q (%v)", calls, err)
	}
	status, err := store.Snapshot(time.Now())
	if err != nil || len(status.ResetEvents) != 1 || !strings.Contains(status.ResetEvents[0].Text, "(late)") {
		t.Fatal("missing late claim", err)
	}
}
