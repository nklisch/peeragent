package claudepool

import (
	"testing"
	"time"

	"github.com/nklisch/peeragent/internal/accountpool"
)

func TestClaudeEarlyReturnAndLaggingReading(t *testing.T) {
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.Local).UTC()
	heldUntil := now.Add(72 * time.Hour)
	cfg := accountpool.Config{Accounts: []accountpool.Account{
		{Name: "amber", Priority: 0, Enabled: true, Automatic: true},
		{Name: "cobalt", Priority: 1, Enabled: true, Automatic: true},
	}}

	st := accountpool.State{
		Accounts: map[string]accountpool.AccountState{
			"amber": {
				Groups: map[string]accountpool.GroupState{
					general: {HeldAt: now, HeldUntil: heldUntil, Stop: "provider"},
				},
			},
		},
	}
	recordWindows(&st, "cobalt", []accountpool.Window{
		{Window: "5h", Fraction: 0.9, ResetAt: now.Add(4 * time.Hour)},
		{Window: "weekly", Fraction: 0.8, ResetAt: now.Add(96 * time.Hour)},
	}, accountpool.QuotaFromProbe, now)

	// Lagging reading within RefusalLag (5m) does not lift the hold.
	tLag := now.Add(2 * time.Minute)
	recordWindows(&st, "amber", []accountpool.Window{
		{Window: "5h", Fraction: 0.9, ResetAt: tLag.Add(4 * time.Hour)},
		{Window: "weekly", Fraction: 0.05, ResetAt: heldUntil},
	}, accountpool.QuotaFromJob, tLag)
	if !st.Account("amber").Groups[general].HeldUntil.Equal(heldUntil) {
		t.Fatal("lagging reading lifted Claude hold prematurely")
	}

	// Reading confirming 0% weekly keeps hold.
	tZero := now.Add(10 * time.Minute)
	recordWindows(&st, "amber", []accountpool.Window{
		{Window: "weekly", Fraction: 0, ResetAt: heldUntil},
	}, accountpool.QuotaFromProbe, tZero)

	// Early return next day: 1st confirming read marks free_since, still held with explanation.
	tFree1 := now.Add(26 * time.Hour)
	recordWindows(&st, "amber", []accountpool.Window{
		{Window: "5h", Fraction: 1.0},
		{Window: "weekly", Fraction: 1.0, ResetAt: heldUntil},
	}, accountpool.QuotaFromProbe, tFree1)
	if st.Account("amber").Groups[general].HeldUntil.IsZero() {
		t.Fatal("first free reading lifted Claude hold without confirmation")
	}
	v1 := snapshot(cfg, st, tFree1.Add(time.Minute))
	ord1 := v1.spendOrder(general, tFree1.Add(time.Minute))
	if ord1.Entries[0].Name != "cobalt" || ord1.Entries[0].Reason != "next job goes here" {
		t.Fatalf("unexpected first place: %+v", ord1.Entries)
	}
	if ord1.Entries[1].Name != "amber" || ord1.Entries[1].State != "held" || ord1.Entries[1].Reason == "" {
		t.Fatalf("expected amber held with explanation, got %+v", ord1.Entries[1])
	}

	// Second confirming reading lifts the hold; amber resets sooner so it goes first.
	tFree2 := tFree1.Add(5 * time.Minute)
	recordWindows(&st, "amber", []accountpool.Window{
		{Window: "5h", Fraction: 1.0},
		{Window: "weekly", Fraction: 1.0, ResetAt: heldUntil},
	}, accountpool.QuotaFromProbe, tFree2)
	if !st.Account("amber").Groups[general].HeldUntil.IsZero() {
		t.Fatal("second confirming reading did not lift Claude hold")
	}
	v2 := snapshot(cfg, st, tFree2.Add(time.Minute))
	ord2 := v2.spendOrder(general, tFree2.Add(time.Minute))
	if ord2.Entries[0].Name != "amber" || ord2.Entries[0].Reason != "next job goes here" {
		t.Fatalf("expected amber first after lift, got %+v", ord2.Entries)
	}
	if ord2.Entries[1].Name != "cobalt" || ord2.Entries[1].Reason != "then this one" {
		t.Fatalf("expected cobalt second ('then this one'), got %+v", ord2.Entries)
	}
}

func TestClaudeModelHoldRequiresFreshModelReadingToLift(t *testing.T) {
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	heldUntil := now.Add(48 * time.Hour)
	st := accountpool.State{
		Accounts: map[string]accountpool.AccountState{
			"amber": {
				Groups: map[string]accountpool.GroupState{
					"fable": {HeldAt: now, HeldUntil: heldUntil, Stop: "provider"},
				},
			},
		},
	}

	// Readings without a fresh fable window must never lift the fable hold.
	for i := 1; i <= 3; i++ {
		at := now.Add(time.Duration(i*10) * time.Minute)
		recordWindows(&st, "amber", []accountpool.Window{
			{Window: "weekly", Fraction: 0.9, ResetAt: heldUntil},
		}, accountpool.QuotaFromJob, at)
		if st.Account("amber").Groups["fable"].HeldUntil.IsZero() {
			t.Fatalf("step %d: reading without fable lifted fable hold", i)
		}
	}

	// Two confirming readings that include fable > 0 lift the fable hold.
	t1 := now.Add(40 * time.Minute)
	recordWindows(&st, "amber", []accountpool.Window{
		{Window: "weekly", Fraction: 0.9, ResetAt: heldUntil},
		{Window: "fable", Fraction: 1.0, ResetAt: heldUntil},
	}, accountpool.QuotaFromProbe, t1)
	if st.Account("amber").Groups["fable"].HeldUntil.IsZero() {
		t.Fatal("first fable free reading lifted hold prematurely")
	}
	t2 := t1.Add(5 * time.Minute)
	recordWindows(&st, "amber", []accountpool.Window{
		{Window: "weekly", Fraction: 0.9, ResetAt: heldUntil},
		{Window: "fable", Fraction: 1.0, ResetAt: heldUntil},
	}, accountpool.QuotaFromProbe, t2)
	if !st.Account("amber").Groups["fable"].HeldUntil.IsZero() {
		t.Fatal("second confirming fable reading did not lift fable hold")
	}
}
