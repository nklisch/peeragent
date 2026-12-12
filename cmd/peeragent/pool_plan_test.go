package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nklisch/peeragent/internal/agypool"
	"github.com/nklisch/peeragent/internal/gemini"
)

func TestPoolStatusAndPlanOutput(t *testing.T) {
	if !agypool.QuotaReadable() {
		t.Skip("quota is read on Linux only")
	}
	store := agypool.Store{Root: t.TempDir()}
	now := time.Now().UTC().Truncate(time.Minute)
	if err := store.Update(now, func(cfg *agypool.Config, st *agypool.State) ([]agypool.Event, error) {
		cfg.Accounts = []agypool.Account{
			{Name: "a", Priority: 0, Enabled: true, Automatic: true},
			{Name: "b", Priority: 1, Enabled: true, Automatic: true},
		}
		*st = agypool.ApplyQuota(*st, "a", agypool.Readings{
			Groups: map[string]agypool.GroupQuota{
				gemini.QuotaGroupGemini: {Windows: []agypool.Window{
					{ID: "gemini-weekly", Window: "weekly", Fraction: 0.8, ResetAt: now.Add(agypool.WeekLength - time.Hour)},
					{ID: "gemini-5h", Window: "5h", Fraction: 0.9, ResetAt: now.Add(4 * time.Hour)},
				}},
			},
			At: now,
		}, agypool.QuotaFromProbe, now)
		*st = agypool.ApplyQuota(*st, "b", agypool.Readings{
			Groups: map[string]agypool.GroupQuota{
				gemini.QuotaGroupGemini: {Windows: []agypool.Window{
					{ID: "gemini-weekly", Window: "weekly", Fraction: 1, ResetAt: now.Add(agypool.WeekLength)},
					{ID: "gemini-5h", Window: "5h", Fraction: 1, ResetAt: now.Add(5 * time.Hour)},
				}},
			},
			At: now,
		}, agypool.QuotaFromProbe, now)
		// Add a retrying priming failure on a's Opus group and an exhausted
		// priming failure on b's Opus group so status displays both.
		accA := st.Accounts["a"]
		if accA.Groups == nil {
			accA.Groups = map[string]agypool.GroupState{}
		}
		gsA := accA.Groups[gemini.QuotaGroupNonGoogle]
		gsA.Prime = &agypool.PrimeRecord{Failures: 1, FailedAt: now, Error: "transient busy"}
		accA.Groups[gemini.QuotaGroupNonGoogle] = gsA
		st.Accounts["a"] = accA

		acc := st.Accounts["b"]
		if acc.Groups == nil {
			acc.Groups = map[string]agypool.GroupState{}
		}
		gs := acc.Groups[gemini.QuotaGroupNonGoogle]
		gs.Prime = &agypool.PrimeRecord{Failures: 4, FailedAt: now, Error: "backend unreachable"}
		acc.Groups[gemini.QuotaGroupNonGoogle] = gs
		st.Accounts["b"] = acc
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}

	var statusBuf bytes.Buffer
	if err := poolStatus(&statusBuf, store, false); err != nil {
		t.Fatal(err)
	}
	statusText := statusBuf.String()
	for _, want := range []string{
		"1 waiting",
		"next priming: b at",
		"waiting for its slot until",
		"Next weekly slot:",
		"retry 1 of 3 at",
		"Priming failed",
		"backend unreachable",
	} {
		if !strings.Contains(statusText, want) {
			t.Fatalf("status output missing %q:\n%s", want, statusText)
		}
	}

	// Copy pool files to a fresh folder without pool.lock and run poolPlan read-only.
	roDir := t.TempDir()
	for _, name := range []string{"pool.json", "state.json", "pool.sqlite"} {
		data, err := os.ReadFile(filepath.Join(store.Root, name))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(roDir, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var planBuf bytes.Buffer
	if err := poolPlan(&planBuf, agypool.Store{Root: roDir}, false, true); err != nil {
		t.Fatal(err)
	}
	planText := planBuf.String()
	for _, want := range []string{
		"Stagger plan (read-only)",
		"simulated rule",
		"hold-minimising",
		"waiting for its slot until",
		"Next priming: b",
	} {
		if !strings.Contains(planText, want) {
			t.Fatalf("plan output missing %q:\n%s", want, planText)
		}
	}
	if _, err := os.Stat(filepath.Join(roDir, "pool.lock")); !os.IsNotExist(err) {
		t.Fatalf("poolPlan created pool.lock: %v", err)
	}
}

func TestPoolResetCountdown(t *testing.T) {
	now := time.Now()
	for d, want := range map[time.Duration]string{
		52*time.Hour + 12*time.Minute: "2d 4h",
		3*time.Hour + 12*time.Minute:  "3h 12m",
		9 * time.Minute:               "9m",
	} {
		at := now.Add(d)
		if got := when(at, now); got != at.Local().Format("2006-01-02 15:04")+" (in "+want+")" {
			t.Errorf("reset in %v: got %q, want date and %q", d, got, want)
		}
	}
}
