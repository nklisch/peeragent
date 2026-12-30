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
	tZero := now.Add(6 * time.Minute)
	recordWindows(&st, "amber", []accountpool.Window{
		{Window: "weekly", Fraction: 0, ResetAt: heldUntil},
	}, accountpool.QuotaFromProbe, tZero)

	// Within 5m..30m of refusal: 1st confirming read marks free_since, still held with explanation.
	tFree1 := now.Add(12 * time.Minute)
	recordWindows(&st, "amber", []accountpool.Window{
		{Window: "5h", Fraction: 1.0},
		{Window: "weekly", Fraction: 1.0, ResetAt: heldUntil},
	}, accountpool.QuotaFromProbe, tFree1)
	if st.Account("amber").Groups[general].HeldUntil.IsZero() {
		t.Fatal("first free reading within 30m lifted Claude hold without confirmation")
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

	// A refusal older than 30m (or with unknown HeldAt) lifts on a single reading.
	stOld := accountpool.State{
		Accounts: map[string]accountpool.AccountState{
			"amber": {Groups: map[string]accountpool.GroupState{
				general: {HeldUntil: heldUntil, Stop: "provider"},
			}},
		},
	}
	recordWindows(&stOld, "amber", []accountpool.Window{
		{Window: "weekly", Fraction: 1.0, ResetAt: heldUntil},
	}, accountpool.QuotaFromProbe, now.Add(time.Hour))
	if !stOld.Account("amber").Groups[general].HeldUntil.IsZero() {
		t.Fatal("unknown-age Claude refusal did not lift on single free reading")
	}

	// A 0% window with a stated reset stays spent an hour after the last reading.
	stSpent := accountpool.State{}
	recordWindows(&stSpent, "amber", []accountpool.Window{
		{Window: "weekly", Fraction: 0, ResetAt: heldUntil},
	}, accountpool.QuotaFromProbe, now)
	vSpent := snapshot(cfg, stSpent, now.Add(time.Hour))
	if vSpent.Routes[general] == "amber" || vSpent.Accounts[0].Groups[0].State != "spent" {
		t.Fatalf("Claude 0%% weekly with reset did not stay spent an hour later: route=%q state=%q", vSpent.Routes[general], vSpent.Accounts[0].Groups[0].State)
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
		at := now.Add(time.Duration(i*5) * time.Minute)
		recordWindows(&st, "amber", []accountpool.Window{
			{Window: "weekly", Fraction: 0.9, ResetAt: heldUntil},
		}, accountpool.QuotaFromJob, at)
		if st.Account("amber").Groups["fable"].HeldUntil.IsZero() {
			t.Fatalf("step %d: reading without fable lifted fable hold", i)
		}
	}

	// Within 30m: two confirming readings that include fable > 0 lift the fable hold.
	t1 := now.Add(20 * time.Minute)
	recordWindows(&st, "amber", []accountpool.Window{
		{Window: "weekly", Fraction: 0.9, ResetAt: heldUntil},
		{Window: "fable", Fraction: 1.0, ResetAt: heldUntil},
	}, accountpool.QuotaFromProbe, t1)
	if st.Account("amber").Groups["fable"].HeldUntil.IsZero() {
		t.Fatal("first fable free reading within 30m lifted hold prematurely")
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
