package accountpool

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func testSpec() *Spec {
	return &Spec{
		Provider:      "agy",
		DisplayName:   "Antigravity",
		CommandName:   "agy-pool",
		Groups:        []string{"gemini"},
		GroupForModel: func(string) string { return "gemini" },
		GroupLabel:    func(string) string { return "Gemini models" },
		GroupShort:    func(string) string { return "Gemini" },
		QuotaReadable: func() bool { return true },
	}
}

func makeReading(at time.Time, weeklyFrac float64, weeklyReset time.Time, fiveFrac float64, fiveReset time.Time) Readings {
	return Readings{
		At: at,
		Groups: map[string]GroupQuota{
			"gemini": {
				Windows: []Window{
					{ID: "gemini-weekly", Window: "weekly", Fraction: weeklyFrac, ResetAt: weeklyReset},
					{ID: "gemini-5h", Window: "5h", Fraction: fiveFrac, ResetAt: fiveReset},
				},
			},
		},
	}
}

func TestLaggingReadingDoesNotLiftHoldEarly(t *testing.T) {
	spec := testSpec()
	cfg := Config{Accounts: []Account{
		{Name: "amber", Priority: 0, Enabled: true, Automatic: true},
		{Name: "cobalt", Priority: 1, Enabled: true, Automatic: true},
	}}
	t0 := time.Date(2026, 12, 27, 14, 0, 0, 0, time.UTC)
	heldUntil := t0.Add(88 * time.Hour)

	st, _ := Observe(spec, State{}, "amber", "neon", Outcome{
		Kind:       KindQuota,
		Message:    "Individual quota reached",
		ResetsAt:   heldUntil,
		ResetFrom:  ResetFromStop,
		QuotaGroup: "gemini",
	}, "job-1", t0)

	// Lagging readings right after refusal (within RefusalLag = 5m) must not lift the hold.
	for _, dt := range []time.Duration{30 * time.Second, 2 * time.Minute, 4 * time.Minute} {
		at := t0.Add(dt)
		st = ApplyQuota(spec, st, "amber", makeReading(at, 0.05, heldUntil, 0.80, at.Add(4*time.Hour)), QuotaFromJob, at)
		if !st.Account("amber").Held(spec, "gemini", at) {
			t.Fatalf("at +%s: lagging reading lifted hold prematurely", dt)
		}
		if got := st.Account("amber").Groups["gemini"].FreeReads; got != 0 {
			t.Fatalf("at +%s: lagging reading counted toward FreeReads=%d", dt, got)
		}
	}

	// First reading past RefusalLag records FreeReads=1 but keeps hold until a second confirming read.
	t6 := t0.Add(6 * time.Minute)
	st = ApplyQuota(spec, st, "amber", makeReading(t6, 0.05, heldUntil, 0.80, t6.Add(4*time.Hour)), QuotaFromProbe, t6)
	if !st.Account("amber").Held(spec, "gemini", t6) {
		t.Fatal("single reading after lag window lifted hold without confirmation")
	}
	if got := st.Account("amber").Groups["gemini"].FreeReads; got != 1 {
		t.Fatalf("expected FreeReads=1, got %d", got)
	}

	// A rapid poll (< RefusalConfirmGap = 1m) does not count as the confirming read.
	t630 := t6.Add(30 * time.Second)
	st = ApplyQuota(spec, st, "amber", makeReading(t630, 0.05, heldUntil, 0.80, t630.Add(4*time.Hour)), QuotaFromProbe, t630)
	if !st.Account("amber").Held(spec, "gemini", t630) {
		t.Fatal("rapid follow-up poll within RefusalConfirmGap lifted hold")
	}

	// When the delayed 0% reading finally arrives, confirmation progress resets.
	t8 := t0.Add(8 * time.Minute)
	st = ApplyQuota(spec, st, "amber", makeReading(t8, 0, heldUntil, 0.80, t8.Add(4*time.Hour)), QuotaFromProbe, t8)
	if got := st.Account("amber").Groups["gemini"]; got.FreeReads != 0 || !got.FreeSince.IsZero() {
		t.Fatalf("0%% reading did not reset FreeReads/FreeSince: %+v", got)
	}
	v := View(spec, cfg, st, nil, t8.Add(time.Minute))
	if v.Accounts[0].Groups[0].State != "spent" {
		t.Fatalf("expected spent once reading agrees with refusal, got %q", v.Accounts[0].Groups[0].State)
	}
}

func TestEarlyReturnLiftsHoldAfterConfirmingReadsAndExplainsPendingHold(t *testing.T) {
	spec := testSpec()
	cfg := Config{Accounts: []Account{
		{Name: "amber", Priority: 0, Enabled: true, Automatic: true},
		{Name: "cobalt", Priority: 1, Enabled: true, Automatic: true},
	}}
	// Within RefusalLag..RefusalOld (5m..30m), 1st free reading keeps the hold
	// with a plain explanation and 2nd confirming reading lifts it.
	loc := time.Local
	tRefusal := time.Date(2026, 12, 30, 12, 40, 0, 0, loc).UTC()
	heldUntil := time.Date(2026, 12, 30, 16, 6, 0, 0, loc).UTC()

	st, _ := Observe(spec, State{}, "amber", "neon", Outcome{
		Kind:       KindQuota,
		Message:    "Individual quota reached",
		ResetsAt:   heldUntil,
		ResetFrom:  ResetFromStop,
		QuotaGroup: "gemini",
	}, "job-1", tRefusal)

	tFree1 := tRefusal.Add(10 * time.Minute)
	st = ApplyQuota(spec, st, "amber", makeReading(tFree1, 1.0, heldUntil, 0.99, tFree1.Add(4*time.Hour)), QuotaFromProbe, tFree1)

	viewAt := tFree1.Add(time.Minute)
	stView := View(spec, cfg, st, nil, viewAt)
	if g := stView.Accounts[0].Groups[0]; g.State != "held" || !g.RefusalHeld {
		t.Fatalf("expected held state while bars look free, got %+v", g)
	}
	var amberPlace Place
	for _, p := range stView.Orders[0].Entries {
		if p.Name == "amber" {
			amberPlace = p
		}
	}
	wantSummary := "refused at 12:40, readings say free since 12:50, trying again"
	if amberPlace.State != "held" || amberPlace.Reason != wantSummary {
		t.Fatalf("got place %+v, want state=held reason=%q", amberPlace, wantSummary)
	}

	// Second confirming reading 5 minutes later lifts the hold.
	tFree2 := tFree1.Add(5 * time.Minute)
	st = ApplyQuota(spec, st, "amber", makeReading(tFree2, 1.0, heldUntil, 0.99, tFree2.Add(4*time.Hour)), QuotaFromProbe, tFree2)
	if st.Account("amber").Held(spec, "gemini", tFree2) {
		t.Fatal("hold was not lifted after second confirming free reading")
	}
	if d := Choose(spec, cfg, st, Request{Model: "neon"}, tFree2.Add(time.Minute)); d.Account != "amber" {
		t.Fatalf("expected lifted amber to be chosen first (soonest reset), got %+v", d)
	}

	// Cross-day refusal summary wording.
	dec27 := time.Date(2026, 12, 27, 12, 0, 0, 0, loc).UTC()
	dec28 := time.Date(2026, 12, 28, 14, 0, 0, 0, loc).UTC()
	dec30 := time.Date(2026, 12, 30, 13, 5, 0, 0, loc).UTC()
	if got := RefusalHoldSummary(dec27, dec28, heldUntil, dec30); got != "refused on Dec 27, readings say free since Dec 28, trying again" {
		t.Fatalf("RefusalHoldSummary = %q", got)
	}
}

func TestOldRefusalAndLegacyStateWritebackLiftOnSingleReading(t *testing.T) {
	spec := testSpec()
	cfg := Config{Accounts: []Account{
		{Name: "amber", Priority: 0, Enabled: true, Automatic: true},
		{Name: "cobalt", Priority: 1, Enabled: true, Automatic: true},
	}}
	tRefusal := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	heldUntil := time.Date(2026, 12, 30, 23, 6, 0, 0, time.UTC)

	// Case 1: Refusal older than RefusalOld (30m) lifts on one free reading.
	st, _ := Observe(spec, State{}, "amber", "neon", Outcome{
		Kind:       KindQuota,
		Message:    "Individual quota reached",
		ResetsAt:   heldUntil,
		ResetFrom:  ResetFromStop,
		QuotaGroup: "gemini",
	}, "job-1", tRefusal)
	tLater := tRefusal.Add(35 * time.Minute)
	st = ApplyQuota(spec, st, "amber", makeReading(tLater, 1.0, heldUntil, 0.99, tLater.Add(4*time.Hour)), QuotaFromProbe, tLater)
	if st.Account("amber").Held(spec, "gemini", tLater) {
		t.Fatal("refusal older than 30m stayed held after a free reading")
	}

	// Case 2: An older binary (e.g. 0.43.4) writes state.json back without
	// held_at, free_since, or free_reads. The next free reading still lifts it
	// in one shot instead of looping forever at free_reads=1.
	stNew, _ := Observe(spec, State{}, "amber", "neon", Outcome{
		Kind:       KindQuota,
		Message:    "Individual quota reached",
		ResetsAt:   heldUntil,
		ResetFrom:  ResetFromStop,
		QuotaGroup: "gemini",
	}, "job-2", tRefusal)
	tRead1 := tRefusal.Add(10 * time.Minute)
	stNew = ApplyQuota(spec, stNew, "amber", makeReading(tRead1, 1.0, heldUntil, 0.99, tRead1.Add(4*time.Hour)), QuotaFromProbe, tRead1)
	if stNew.Account("amber").Groups["gemini"].FreeReads != 1 {
		t.Fatalf("expected FreeReads=1 before legacy writeback, got %+v", stNew.Account("amber").Groups["gemini"])
	}

	// Simulate an older worker round-tripping state.json through the v0.43.4 schema.
	type legacyGroupState struct {
		HeldUntil time.Time `json:"held_until,omitzero"`
		Stop      string    `json:"stop,omitempty"`
		Model     string    `json:"model,omitempty"`
		Resets    []Reset   `json:"resets,omitempty"`
	}
	type legacyAccountState struct {
		LastUsedAt time.Time                   `json:"last_used_at,omitzero"`
		Groups     map[string]legacyGroupState `json:"groups,omitempty"`
	}
	type legacyState struct {
		Accounts map[string]legacyAccountState `json:"accounts,omitempty"`
		Active   map[string]string             `json:"active,omitempty"`
	}
	raw, err := json.Marshal(jobState(stNew))
	if err != nil {
		t.Fatal(err)
	}
	var old legacyState
	if err := json.Unmarshal(raw, &old); err != nil {
		t.Fatal(err)
	}
	stripped, err := json.Marshal(old)
	if err != nil {
		t.Fatal(err)
	}
	var reloaded State
	if err := json.Unmarshal(stripped, &reloaded); err != nil {
		t.Fatal(err)
	}
	// Overlay existing quota from SQLite, as Store.load does.
	reloaded = quotaOf(stNew).overlay(reloaded)
	if g := reloaded.Account("amber").Groups["gemini"]; !g.HeldAt.IsZero() || g.FreeReads != 0 || g.HeldUntil.IsZero() {
		t.Fatalf("legacy round-trip did not strip new fields as expected: %+v", g)
	}

	tRead2 := tRead1.Add(14 * time.Minute)
	reloaded = ApplyQuota(spec, reloaded, "amber", makeReading(tRead2, 1.0, heldUntil, 0.99, tRead2.Add(4*time.Hour)), QuotaFromProbe, tRead2)
	if reloaded.Account("amber").Held(spec, "gemini", tRead2) {
		t.Fatal("hold survived after legacy state writeback and a fresh free reading")
	}
	if d := Choose(spec, cfg, reloaded, Request{Model: "neon"}, tRead2.Add(time.Minute)); d.Account != "amber" {
		t.Fatalf("expected lifted amber first, got %+v", d)
	}
}

func TestEmptyWindowWithResetStaysSpentPastFresh(t *testing.T) {
	spec := testSpec()
	cfg := Config{Accounts: []Account{
		{Name: "amber", Priority: 0, Enabled: true, Automatic: true},
		{Name: "cobalt", Priority: 1, Enabled: true, Automatic: true},
	}}
	tRead := time.Date(2026, 12, 30, 20, 35, 0, 0, time.UTC)
	jan3 := time.Date(2027, 1, 3, 21, 3, 0, 0, time.UTC)
	jan5 := time.Date(2027, 1, 5, 1, 38, 0, 0, time.UTC)

	st := ApplyQuota(spec, State{}, "amber", makeReading(tRead, 0, jan3, 1.0, tRead.Add(5*time.Hour)), QuotaFromProbe, tRead)
	st = ApplyQuota(spec, st, "cobalt", makeReading(tRead, 0.55, jan5, 0.90, tRead.Add(4*time.Hour)), QuotaFromProbe, tRead)

	// One hour after the last reading (well past Fresh=10m), amber's 0% week
	// with reset Jan 3 must STILL be spent, not ready.
	hourLater := tRead.Add(time.Hour)
	if !st.Account("amber").HeldFor(spec, cfg.Accounts[0], "gemini", hourLater, true) {
		t.Fatal("0% weekly window with stated reset became ready an hour after reading")
	}
	if d := Choose(spec, cfg, st, Request{Model: "neon"}, hourLater); d.Account != "cobalt" {
		t.Fatalf("Choose picked spent amber an hour after reading: %+v", d)
	}
	v := View(spec, cfg, st, nil, hourLater)
	if v.Accounts[0].Groups[0].State != "spent" {
		t.Fatalf("amber state an hour after 0%% reading = %q, want spent", v.Accounts[0].Groups[0].State)
	}
	if reason := v.Accounts[0].Groups[0].Stop; !strings.Contains(reason, "weekly limit used up") {
		t.Fatalf("amber stop reason = %q, want weekly limit used up", reason)
	}
	if v.Orders[0].Entries[0].Name != "cobalt" || v.Orders[0].Entries[1].Name != "amber" || v.Orders[0].Entries[1].State != "spent" {
		t.Fatalf("unexpected order an hour after 0%% reading: %+v", v.Orders[0].Entries)
	}

	// Once the reset date passes, amber is no longer held.
	if st.Account("amber").HeldFor(spec, cfg.Accounts[0], "gemini", jan3, true) {
		t.Fatal("after reset date passed, amber stayed held")
	}
	if d := Choose(spec, cfg, st, Request{Model: "neon", Only: "amber"}, jan3); d.Account != "amber" {
		t.Fatalf("after reset date passed, pinned amber failed: %+v", d)
	}

	// Or if a newer reading shows room before Jan 3, amber becomes ready immediately.
	stRefilled := ApplyQuota(spec, st, "amber", makeReading(hourLater, 1.0, jan3, 1.0, hourLater.Add(5*time.Hour)), QuotaFromProbe, hourLater)
	if d := Choose(spec, cfg, stRefilled, Request{Model: "neon"}, hourLater.Add(time.Minute)); d.Account != "amber" {
		t.Fatalf("after newer reading showed room, expected amber first, got %+v", d)
	}
}

func TestFixedUnusedWeekGoesBeforeLaterPartiallyUsedWeek(t *testing.T) {
	spec := testSpec()
	cfg := Config{Accounts: []Account{
		{Name: "cobalt", Priority: 0, Enabled: true, Automatic: true},
		{Name: "amber", Priority: 1, Enabled: true, Automatic: true},
		{Name: "cedar", Priority: 2, Enabled: true, Automatic: true},
	}}
	now := time.Date(2026, 12, 30, 20, 5, 0, 0, time.UTC)
	jan2 := time.Date(2027, 1, 2, 3, 2, 0, 0, time.UTC)
	jan5 := time.Date(2027, 1, 5, 1, 38, 0, 0, time.UTC)

	st := State{}
	// cobalt: 45% used (55% left), resets Jan 5.
	st = ApplyQuota(spec, st, "cobalt", makeReading(now, 0.55, jan5, 1.0, now.Add(5*time.Hour)), QuotaFromProbe, now)
	// amber: 0% used (100% left), FIXED reset Jan 2 (2.3 days away, not sliding).
	st = ApplyQuota(spec, st, "amber", makeReading(now, 1.0, jan2, 0.99, now.Add(4*time.Hour)), QuotaFromProbe, now)
	// cedar: 0% used (100% left), SLIDING reset now+7d (unstarted).
	st = ApplyQuota(spec, st, "cedar", makeReading(now, 1.0, now.Add(WeekLength), 1.0, now.Add(5*time.Hour)), QuotaFromProbe, now)

	if reset, ok := st.Account("amber").WeeklyReset(spec, "gemini", now); !ok || !reset.Equal(jan2) {
		t.Fatalf("amber fixed unused week not recognized: ok=%v reset=%v", ok, reset)
	}
	if _, ok := st.Account("cedar").WeeklyReset(spec, "gemini", now); ok {
		t.Fatal("cedar sliding unstarted week falsely treated as started")
	}

	d := Choose(spec, cfg, st, Request{Model: "neon"}, now.Add(time.Minute))
	if d.Account != "amber" {
		t.Fatalf("expected amber (ends Jan 2) before cobalt (ends Jan 5), got %+v", d)
	}

	status := View(spec, cfg, st, nil, now.Add(time.Minute))
	entries := status.Orders[0].Entries
	if len(entries) != 3 {
		t.Fatalf("entries: %+v", entries)
	}
	if entries[0].Name != "amber" || entries[0].Reason != "next job goes here" {
		t.Fatalf("rank 1 = %+v, want amber / next job goes here", entries[0])
	}
	if entries[1].Name != "cobalt" || entries[1].Reason != "then this one" {
		t.Fatalf("rank 2 = %+v, want cobalt / then this one", entries[1])
	}
}

func TestAtLimitIsDistinctFromSpent(t *testing.T) {
	spec := testSpec()
	stop90 := 90
	cfg := Config{Accounts: []Account{
		{Name: "amber", Priority: 0, Enabled: true, Automatic: true, Thresholds: &Thresholds{StopWeekly: &stop90}},
		{Name: "cobalt", Priority: 1, Enabled: true, Automatic: true},
	}}
	now := time.Date(2026, 12, 30, 20, 0, 0, 0, time.UTC)
	reset := now.Add(48 * time.Hour)

	st := ApplyQuota(spec, State{}, "amber", makeReading(now, 0.08, reset, 0.80, now.Add(4*time.Hour)), QuotaFromProbe, now)
	st = ApplyQuota(spec, st, "cobalt", makeReading(now, 0, reset, 0.80, now.Add(4*time.Hour)), QuotaFromProbe, now)

	v := View(spec, cfg, st, nil, now.Add(time.Minute))
	if v.Accounts[0].Groups[0].State != "at_limit" {
		t.Fatalf("amber at 92%% / 90%% limit: got state %q, want at_limit", v.Accounts[0].Groups[0].State)
	}
	if v.Accounts[1].Groups[0].State != "spent" {
		t.Fatalf("cobalt at 100%% used: got state %q, want spent", v.Accounts[1].Groups[0].State)
	}
	for _, p := range v.Orders[0].Entries {
		if p.Name == "amber" && (!strings.HasPrefix(p.Reason, "limit reached") || p.State != "at_limit") {
			t.Fatalf("amber order entry: %+v", p)
		}
		if p.Name == "cobalt" && (!strings.HasPrefix(p.Reason, "spent until") || p.State != "spent") {
			t.Fatalf("cobalt order entry: %+v", p)
		}
	}
}
