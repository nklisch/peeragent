package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/nklisch/peeragent/internal/codexpool"
	"github.com/nklisch/peeragent/internal/input"
	"github.com/nklisch/peeragent/internal/testsupport/fakecodex"
)

// Finding 6: Both `peeragent codex-pool refresh NAME` and
// `peeragent codex-pool refresh` (all accounts) read usage only and never
// spend a planned reset credit.
func TestCodexPoolCLIRefreshDoesNotSpendPlannedCredit(t *testing.T) {
	fakecodex.Install(t)
	t.Setenv("FAKE_CODEX_EMAIL", "cli@example.invalid")
	root := t.TempDir()
	t.Setenv(codexpool.RootEnv, root)

	store := codexpool.Store{Root: root}
	if _, err := store.Add(t.Context(), codexpool.SignInIO{}, codexpool.AddOptions{Name: "blue"}); err != nil {
		t.Fatal(err)
	}
	if err := store.PlanReset("blue", "rc_1", true); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(store.AccountDir("blue"), "fake-spent"), []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Named CLI refresh
	if err := runCodexPoolCommand(t.Context(), &input.PoolRequest{Provider: "codex", Command: "refresh", Name: "blue"}); err != nil {
		t.Fatalf("codex-pool refresh blue: %v", err)
	}
	// All-accounts CLI refresh (empty Name)
	if err := runCodexPoolCommand(t.Context(), &input.PoolRequest{Provider: "codex", Command: "refresh"}); err != nil {
		t.Fatalf("codex-pool refresh: %v", err)
	}

	status, err := store.Snapshot(time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	a := status.Accounts[0]
	if a.Groups[0].State != "spent" {
		t.Fatalf("expected spent state, got %q", a.Groups[0].State)
	}
	if !a.PlannedResets["rc_1"] || len(a.ScheduledResets) != 0 {
		t.Fatalf("CLI refresh altered planned/scheduled resets: planned=%v scheduled=%v", a.PlannedResets, a.ScheduledResets)
	}
	if _, err := os.Stat(filepath.Join(store.AccountDir("blue"), "fake-reset-consumed")); !os.IsNotExist(err) {
		t.Fatal("CLI refresh consumed planned reset credit")
	}
}
