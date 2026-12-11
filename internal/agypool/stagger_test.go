package agypool

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/nklisch/peeragent/internal/gemini"
)

// A held account is not chosen before its slot; after the slot it is chosen.
// A pool refusal's usage_resets_at counts slots, and a resumed session still
// keeps its own account while it has room, held or not.
func TestHeldAccountNotChosenBeforeSlot(t *testing.T) {
	if !QuotaReadable() {
		t.Skip("quota is read on Linux only")
	}
	// Two enabled automatic accounts -> spacing is 7/2 days = 84h.
	// a started at t0 (weekly ends t0+168h) and is spent on its weekly limit.
	// b is unstarted (weekly fraction 1.0): its slot is t0 + 84h.
	spacing := WeekLength / 2
	slot := t0.Add(spacing)
	before := slot.Add(-time.Hour)
	// Read a freshly at before (and at slot) so a's empty weekly limit holds it.
	st := readAs(State{}, "a", limits(0, t0.Add(WeekLength), 0.9, before.Add(3*time.Hour)), before)
	st = readAs(st, "b", limits(1, before.Add(WeekLength), 1, before.Add(5*time.Hour)), before)

	// Before the slot: b is held, so unpinned choice refuses with ResetsAt == slot.
	if d := Choose(two(), st, Request{Model: neon}, before); d.Refusal == nil {
		t.Fatalf("chose held account before slot: %+v", d)
	} else if d.Refusal.Kind != gemini.KindQuota || d.Refusal.Scope != gemini.ScopePool || !d.Refusal.ResetsAt.Equal(slot) {
		t.Fatalf("refusal before slot = %+v, want quota/pool resets_at %v", d.Refusal, slot)
	}

	// Resumed session on b still keeps b while b has room, even while slot-held.
	if d := Choose(two(), st, Request{Model: neon, Prefer: "b"}, before); d.Account != "b" || d.Reason != ReasonResumed {
		t.Fatalf("resumed session did not keep held account b: %+v", d)
	}

	// Control: at and after the slot, b is chosen (with a still freshly spent).
	for _, at := range []time.Time{slot, slot.Add(time.Minute)} {
		stAt := readAs(st, "a", limits(0, t0.Add(WeekLength), 0.9, at.Add(3*time.Hour)), at)
		if d := Choose(two(), stAt, Request{Model: neon}, at); d.Account != "b" || d.Refusal != nil {
			t.Fatalf("at %v (slot %v): got %+v, want b", at, slot, d)
		}
	}
}

// When every running account's weekly limit is empty, usage_resets_at counts
// the first account's next slot past its week end, not just its week end.
func TestPoolRefusalCountsSlotPastWeekEnd(t *testing.T) {
	if !QuotaReadable() {
		t.Skip("quota is read on Linux only")
	}
	// Three accounts (spacing 56h):
	// a ends t0+24h (started t0-144h), b ends t0+96h (started t0-72h),
	// c ends t0+144h (started t0-24h).
	// Latest start is c at t0-24h -> a's next slot is t0-24h + 56h = t0+32h
	// (8h after a's week ends at t0+24h).
	st := readAs(State{}, "a", limits(0, t0.Add(24*time.Hour), 0.9, t0.Add(3*time.Hour)), t0)
	st = readAs(st, "b", limits(0, t0.Add(96*time.Hour), 0.9, t0.Add(3*time.Hour)), t0)
	st = readAs(st, "c", limits(0, t0.Add(144*time.Hour), 0.9, t0.Add(3*time.Hour)), t0)

	want := t0.Add(32 * time.Hour)
	d := Choose(three(), st, Request{Model: neon}, t0.Add(time.Minute))
	if d.Refusal == nil || d.Refusal.Kind != gemini.KindQuota || !d.Refusal.ResetsAt.Equal(want) {
		t.Fatalf("refusal = %+v, want ResetsAt %v (not week end %v)", d.Refusal, want, t0.Add(24*time.Hour))
	}

	// Control: if a is only spent on its 5h window (week still has room),
	// ResetsAt is the 5h reset (t0+3h), not its next week's slot.
	st5 := readAs(st, "a", limits(0.4, t0.Add(24*time.Hour), 0, t0.Add(3*time.Hour)), t0.Add(time.Minute))
	d5 := Choose(three(), st5, Request{Model: neon}, t0.Add(2*time.Minute))
	if d5.Refusal == nil || !d5.Refusal.ResetsAt.Equal(t0.Add(3*time.Hour)) {
		t.Fatalf("5h control refusal = %+v, want %v", d5.Refusal, t0.Add(3*time.Hour))
	}
}

// A pinned --account job takes a held account, and starting its week shifts
// the slot plan for the other accounts.
func TestPinnedJobTakesHeldAccountAndShiftsSlot(t *testing.T) {
	if !QuotaReadable() {
		t.Skip("quota is read on Linux only")
	}
	spacing := WeekLength / 2 // 84h
	st := readAs(State{}, "a", limits(0.8, t0.Add(WeekLength), 0.9, t0.Add(3*time.Hour)), t0)
	st = readAs(st, "b", limits(1, t0.Add(WeekLength), 1, t0.Add(5*time.Hour)), t0)

	now := t0.Add(10 * time.Hour)
	// Control: unpinned choice skips held b (picks a; and if a is tried, refuses).
	if d := Choose(two(), st, Request{Model: neon, Tried: []string{"a"}}, now); d.Refusal == nil {
		t.Fatalf("control: unpinned chose held b: %+v", d)
	}
	// Pinned job takes held b.
	if d := Choose(two(), st, Request{Model: neon, Only: "b"}, now); d.Account != "b" || d.Reason != ReasonPinned {
		t.Fatalf("pinned did not take held b: %+v", d)
	}
	// Once the pinned job starts b's week at now (reset = now + 7d), b's next
	// slot shifts from t0+84h to a's end + spacing = t0 + 168h + 84h = t0 + 252h.
	stAfter := readAs(st, "b", limits(0.95, now.Add(WeekLength), 0.9, now.Add(5*time.Hour)), now)
	plan := PlanGroup(two(), stAfter, gemini.QuotaGroupGemini, now.Add(time.Minute))
	bSlot, ok := plan.SlotFor("b")
	if !ok || !bSlot.WeekStarted.Equal(now) || !bSlot.HeldUntil.IsZero() {
		t.Fatalf("after pinned start, b slot = %+v (ok=%v)", bSlot, ok)
	}
	wantShifted := t0.Add(WeekLength + spacing)
	if !bSlot.NextSlot.Equal(wantShifted) {
		t.Fatalf("b's shifted slot = %v, want %v", bSlot.NextSlot, wantShifted)
	}
}

// Priming fires once at the slot: not before it, and never twice for one week
// (even if agy's reading has not dropped below 1.0 yet).
func TestPrimingFiresOnceAtSlot(t *testing.T) {
	if !QuotaReadable() {
		t.Skip("quota is read on Linux only")
	}
	seam(t, &runningJobs, func() (map[string][]RunningJob, error) { return nil, nil })

	store := poolWith(t) // a, b enabled automatic -> spacing 84h
	slot := t0.Add(WeekLength / 2)
	if err := store.Update(t0, func(_ *Config, st *State) ([]Event, error) {
		*st = readAs(*st, "a", limits(0.8, t0.Add(WeekLength), 0.9, t0.Add(3*time.Hour)), t0)
		*st = readAs(*st, "b", limits(1, t0.Add(WeekLength), 1, t0.Add(5*time.Hour)), t0)
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}

	var primed []string
	now := slot.Add(-time.Minute)
	clock := func() time.Time { return now }
	run := func(_ context.Context, account, group string) error {
		primed = append(primed, account+":"+group)
		return nil
	}

	// Control 1: before the slot, priming does not fire.
	if acct, ran, err := store.PrimeNext(context.Background(), gemini.QuotaGroupGemini, clock, nil, run); err != nil || ran || acct != "" {
		t.Fatalf("before slot: acct=%q ran=%v err=%v", acct, ran, err)
	}

	// At the slot: priming fires once on b.
	now = slot
	if acct, ran, err := store.PrimeNext(context.Background(), gemini.QuotaGroupGemini, clock, nil, run); err != nil || !ran || acct != "b" {
		t.Fatalf("at slot: acct=%q ran=%v err=%v", acct, ran, err)
	}

	// Control 2: immediately after and days later within b's week, never
	// primes b a second time even without a quota update below 1.0.
	// (After a's week ends at t0+168h, a primes once at its own slot; b still
	// does not prime a second time before slot+168h.)
	for _, later := range []time.Time{slot.Add(time.Minute), slot.Add(24 * time.Hour), slot.Add(83 * time.Hour)} {
		now = later
		if acct, ran, err := store.PrimeNext(context.Background(), gemini.QuotaGroupGemini, clock, nil, run); err != nil || ran || acct != "" {
			t.Fatalf("within same week (%v): acct=%q ran=%v err=%v", later, acct, ran, err)
		}
	}
	if len(primed) != 1 || primed[0] != "b:gemini" {
		t.Fatalf("primed calls = %v, want [b:gemini]", primed)
	}
	// Even right before b's week ends (after a starts its next week at t0+168h),
	// b is still not primed a second time.
	now = t0.Add(WeekLength)
	if acct, ran, err := store.PrimeNext(context.Background(), gemini.QuotaGroupGemini, clock, nil, run); err != nil || !ran || acct != "a" {
		t.Fatalf("a's next slot: acct=%q ran=%v err=%v", acct, ran, err)
	}
	now = slot.Add(WeekLength - time.Minute)
	if acct, ran, err := store.PrimeNext(context.Background(), gemini.QuotaGroupGemini, clock, nil, run); err != nil || ran || acct != "" {
		t.Fatalf("b primed twice before week end: acct=%q ran=%v err=%v", acct, ran, err)
	}
}

// A passed slot primes at once (control: a future slot does not).
func TestPassedSlotPrimesAtOnce(t *testing.T) {
	if !QuotaReadable() {
		t.Skip("quota is read on Linux only")
	}
	seam(t, &runningJobs, func() (map[string][]RunningJob, error) { return nil, nil })

	for _, tc := range []struct {
		name      string
		at        time.Time
		wantPrime bool
	}{
		{"slot already passed by 12h", t0.Add(WeekLength/2 + 12*time.Hour), true},
		{"control: slot still 12h ahead", t0.Add(WeekLength/2 - 12*time.Hour), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := poolWith(t)
			if err := store.Update(t0, func(_ *Config, st *State) ([]Event, error) {
				*st = readAs(*st, "a", limits(0.8, t0.Add(WeekLength), 0.9, t0.Add(3*time.Hour)), t0)
				*st = readAs(*st, "b", limits(1, t0.Add(WeekLength), 1, t0.Add(5*time.Hour)), t0)
				return nil, nil
			}); err != nil {
				t.Fatal(err)
			}
			calls := 0
			acct, ran, err := store.PrimeNext(context.Background(), gemini.QuotaGroupGemini, func() time.Time { return tc.at }, nil, func(context.Context, string, string) error {
				calls++
				return nil
			})
			if err != nil || ran != tc.wantPrime || calls != boolInt(tc.wantPrime) || (tc.wantPrime && acct != "b") {
				t.Fatalf("acct=%q ran=%v calls=%d err=%v, want prime=%v", acct, ran, calls, err, tc.wantPrime)
			}
		})
	}
}

// Five-hour windows are never primed: an account with a running weekly window
// and an unstarted or expired 5-hour window is not primed.
func TestFiveHourWindowsAreNeverPrimed(t *testing.T) {
	if !QuotaReadable() {
		t.Skip("quota is read on Linux only")
	}
	seam(t, &runningJobs, func() (map[string][]RunningJob, error) { return nil, nil })

	store := poolWith(t)
	// Both a and b have running weekly windows; b's 5-hour window is unstarted
	// (fraction 1.0) and a's 5-hour window expired an hour ago.
	now := t0.Add(2 * time.Hour)
	if err := store.Update(t0, func(_ *Config, st *State) ([]Event, error) {
		*st = readAs(*st, "a", limits(0.8, t0.Add(5*24*time.Hour), 0.5, t0.Add(time.Hour)), t0)
		*st = readAs(*st, "b", limits(0.7, t0.Add(2*24*time.Hour), 1.0, t0.Add(5*time.Hour)), t0)
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}
	calls := 0
	run := func(context.Context, string, string) error { calls++; return nil }
	if _, ran, err := store.PrimeNext(context.Background(), gemini.QuotaGroupGemini, func() time.Time { return now }, nil, run); err != nil || ran || calls != 0 {
		t.Fatalf("primed while weekly windows running: ran=%v calls=%d err=%v", ran, calls, err)
	}

	// Control: once b's weekly window ends (t0+2d) and spacing from a's start
	// (t0-2d + 84h = t0+36h <= t0+48h) has passed, b IS primed.
	afterBWeek := t0.Add(2*24*time.Hour + time.Minute)
	if acct, ran, err := store.PrimeNext(context.Background(), gemini.QuotaGroupGemini, func() time.Time { return afterBWeek }, nil, run); err != nil || !ran || acct != "b" || calls != 1 {
		t.Fatalf("control after weekly end: acct=%q ran=%v calls=%d err=%v", acct, ran, calls, err)
	}
}

// Priming never runs while a job is already running on that account and group.
func TestPrimingSkipsAccountWithRunningJobInSameGroup(t *testing.T) {
	if !QuotaReadable() {
		t.Skip("quota is read on Linux only")
	}
	var mu sync.Mutex
	running := map[string][]RunningJob{}
	seam(t, &runningJobs, func() (map[string][]RunningJob, error) {
		mu.Lock()
		defer mu.Unlock()
		return running, nil
	})

	store := poolWith(t)
	slot := t0.Add(WeekLength / 2)
	if err := store.Update(t0, func(_ *Config, st *State) ([]Event, error) {
		*st = readAs(*st, "a", limits(0.8, t0.Add(WeekLength), 0.9, t0.Add(3*time.Hour)), t0)
		*st = readAs(*st, "b", limits(1, t0.Add(WeekLength), 1, t0.Add(5*time.Hour)), t0)
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}

	calls := 0
	run := func(context.Context, string, string) error { calls++; return nil }
	clock := func() time.Time { return slot }

	// Same group job running on b -> do not prime.
	mu.Lock()
	running["b"] = []RunningJob{{JobID: "j1", Group: gemini.QuotaGroupGemini}}
	mu.Unlock()
	if _, ran, err := store.PrimeNext(context.Background(), gemini.QuotaGroupGemini, clock, nil, run); err != nil || ran || calls != 0 {
		t.Fatalf("primed while same-group job running: ran=%v calls=%d err=%v", ran, calls, err)
	}

	// Control: a job on the other group (Opus) does not block Gemini priming.
	mu.Lock()
	running["b"] = []RunningJob{{JobID: "j2", Group: gemini.QuotaGroupNonGoogle}}
	mu.Unlock()
	if acct, ran, err := store.PrimeNext(context.Background(), gemini.QuotaGroupGemini, clock, nil, run); err != nil || !ran || acct != "b" || calls != 1 {
		t.Fatalf("control other-group job: acct=%q ran=%v calls=%d err=%v", acct, ran, calls, err)
	}
}

// A failed priming job backs off across 1m, 10m and 1h (3 retries, 4 attempts
// total), shows which retry is next in View, then gives up until the next slot
// and never loops. Control: a successful retry clears the failure.
func TestFailedPrimingBacksOffAcrossSlotAndStops(t *testing.T) {
	if !QuotaReadable() {
		t.Skip("quota is read on Linux only")
	}
	seam(t, &runningJobs, func() (map[string][]RunningJob, error) { return nil, nil })

	for _, tc := range []struct {
		name           string
		succeedOnCall  int // 0 means always fail
		wantCalls      int
		wantPrimeState string
	}{
		{"all 4 attempts fail: backs off 1m, 10m, 1h then stops", 0, 4, "failed"},
		{"control: retry 2 succeeds and clears failure", 3, 3, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := poolWith(t)
			slot := t0.Add(WeekLength / 2)
			if err := store.Update(t0, func(_ *Config, st *State) ([]Event, error) {
				*st = readAs(*st, "a", limits(0.8, t0.Add(WeekLength), 0.9, t0.Add(3*time.Hour)), t0)
				*st = readAs(*st, "b", limits(1, t0.Add(WeekLength), 1, t0.Add(5*time.Hour)), t0)
				return nil, nil
			}); err != nil {
				t.Fatal(err)
			}

			now := slot
			clock := func() time.Time { return now }
			calls := 0
			run := func(context.Context, string, string) error {
				calls++
				if tc.succeedOnCall > 0 && calls == tc.succeedOnCall {
					return nil
				}
				return errors.New("agy exited 1: backend unreachable")
			}

			// Attempt 1 fails at slot.
			if _, ran, err := store.PrimeNext(context.Background(), gemini.QuotaGroupGemini, clock, nil, run); !ran || err == nil {
				t.Fatalf("attempt 1: ran=%v err=%v", ran, err)
			}

			// Walk each backoff step (1m, 10m, 1h), checking both the hold
			// before each retry and View's NextRetry/NextRetryAt.
			expectedDelays := []time.Duration{time.Minute, 10 * time.Minute, time.Hour}
			lastFail := slot
			for i, delay := range expectedDelays {
				retryNum := i + 1
				wantAt := lastFail.Add(delay)

				// Just before backoff expires: does not run, View names retryNum & wantAt.
				now = wantAt.Add(-time.Second)
				if _, ran, err := store.PrimeNext(context.Background(), gemini.QuotaGroupGemini, clock, nil, run); ran || err != nil {
					t.Fatalf("before retry %d: ran=%v err=%v", retryNum, ran, err)
				}
				cfg, st, _ := store.Load()
				ps := primeStatusOf(View(cfg, st, nil, now), "b", gemini.QuotaGroupGemini)
				if ps == nil || ps.State != "retrying" || ps.NextRetry != retryNum || ps.MaxRetries != 3 || !ps.NextRetryAt.Equal(wantAt) {
					t.Fatalf("before retry %d view = %+v, want retrying %d/3 at %v", retryNum, ps, retryNum, wantAt)
				}

				// At backoff expiry: retry runs.
				now = wantAt
				if _, ran, err := store.PrimeNext(context.Background(), gemini.QuotaGroupGemini, clock, nil, run); !ran {
					t.Fatalf("retry %d did not run at %v (err=%v)", retryNum, now, err)
				} else if err == nil {
					break
				}
				lastFail = now
			}

			// Many ticks later inside the same slot: never loops.
			for _, step := range []time.Duration{5 * time.Minute, time.Hour, 24 * time.Hour, 48 * time.Hour} {
				now = lastFail.Add(step)
				if _, ran, err := store.PrimeNext(context.Background(), gemini.QuotaGroupGemini, clock, nil, run); ran || err != nil {
					t.Fatalf("looped at +%v: ran=%v err=%v", step, ran, err)
				}
			}
			if calls != tc.wantCalls {
				t.Fatalf("calls = %d, want %d", calls, tc.wantCalls)
			}

			cfg, st, err := store.Load()
			if err != nil {
				t.Fatal(err)
			}
			got := primeStatusOf(View(cfg, st, nil, now), "b", gemini.QuotaGroupGemini)
			if tc.wantPrimeState == "" {
				if got != nil {
					t.Fatalf("control: expected cleared priming status, got %+v", got)
				}
			} else if got == nil || got.State != tc.wantPrimeState || got.Attempts != 4 || got.Error == "" {
				t.Fatalf("priming status = %+v, want state=%q attempts=4 with error", got, tc.wantPrimeState)
			}

			// When all attempts failed, a new slot (triggered by account a
			// starting its next week at t0+168h, placing b's next slot at
			// t0+168h+84h) lets b try again rather than waiting a full week.
			if tc.succeedOnCall == 0 {
				nextAStart := t0.Add(WeekLength)
				if err := store.Update(nextAStart, func(_ *Config, st *State) ([]Event, error) {
					*st = readAs(*st, "a", limits(0.9, nextAStart.Add(WeekLength), 0.9, nextAStart.Add(4*time.Hour)), nextAStart)
					return nil, nil
				}); err != nil {
					t.Fatal(err)
				}
				now = nextAStart.Add(WeekLength / 2)
				if acct, ran, _ := store.PrimeNext(context.Background(), gemini.QuotaGroupGemini, clock, nil, run); !ran || acct != "b" {
					t.Fatalf("next slot after a's new week did not retry b: acct=%q ran=%v", acct, ran)
				}
			}
		})
	}
}

func primeStatusOf(view Status, account, group string) *PrimeStatus {
	for _, acc := range view.Accounts {
		if acc.Name == account {
			for _, g := range acc.Groups {
				if g.Group == group {
					return g.Priming
				}
			}
		}
	}
	return nil
}

// Priming records live in prime.json, so an older binary rewriting both
// state.json and quota.json without prime fields cannot erase them (S3).
func TestPrimeRecordsSurviveOldBinaryRewritingStateAndQuota(t *testing.T) {
	if !QuotaReadable() {
		t.Skip("quota is read on Linux only")
	}
	seam(t, &runningJobs, func() (map[string][]RunningJob, error) { return nil, nil })

	for _, tc := range []struct {
		name      string
		dropPrime bool
		wantKept  bool
	}{
		{"old binary rewrites state.json and quota.json without prime", false, true},
		{"control: prime.json removed too", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := poolWith(t)
			slot := t0.Add(WeekLength / 2)
			if err := store.Update(t0, func(_ *Config, st *State) ([]Event, error) {
				*st = readAs(*st, "a", limits(0.8, t0.Add(WeekLength), 0.9, t0.Add(3*time.Hour)), t0)
				*st = readAs(*st, "b", limits(1, t0.Add(WeekLength), 1, t0.Add(5*time.Hour)), t0)
				return nil, nil
			}); err != nil {
				t.Fatal(err)
			}
			// Prime b for Gemini (PrimedAt) and record a failure for Opus (a goes first on Opus).
			if acct, ran, err := store.PrimeNext(context.Background(), gemini.QuotaGroupGemini, func() time.Time { return slot }, nil, func(context.Context, string, string) error { return nil }); err != nil || !ran || acct != "b" {
				t.Fatalf("gemini prime: acct=%q ran=%v err=%v", acct, ran, err)
			}
			if acct, ran, _ := store.PrimeNext(context.Background(), gemini.QuotaGroupNonGoogle, func() time.Time { return slot }, nil, func(context.Context, string, string) error { return errors.New("boom") }); !ran || acct != "a" {
				t.Fatalf("opus prime: acct=%q ran=%v", acct, ran)
			}

			// Simulate e9c9691 rewriting state.json and quota.json without any prime field.
			if err := writeJSON(filepath.Join(store.Root, "state.json"), map[string]any{"accounts": map[string]any{}}); err != nil {
				t.Fatal(err)
			}
			if err := writeJSON(filepath.Join(store.Root, "quota.json"), map[string]any{"accounts": map[string]any{}}); err != nil {
				t.Fatal(err)
			}
			if tc.dropPrime {
				_ = os.Remove(filepath.Join(store.Root, "prime.json"))
			}

			_, st, err := store.Load()
			if err != nil {
				t.Fatal(err)
			}
			gp := st.Accounts["b"].Groups[gemini.QuotaGroupGemini].Prime
			op := st.Accounts["a"].Groups[gemini.QuotaGroupNonGoogle].Prime
			kept := gp != nil && !gp.PrimedAt.IsZero() && op != nil && op.Failures == 1
			if kept != tc.wantKept {
				t.Fatalf("kept=%v (gp=%+v op=%+v), want %v", kept, gp, op, tc.wantKept)
			}
		})
	}
}

// A failed priming that may have started the week must not let the next
// account prime in lockstep (S4): recent unprobed failure guards the group,
// probing the failed account first detects a started week, and a running job
// on an unstarted account blocks lockstep priming.
func TestFailedPrimeDoesNotStartNextAccountInLockstep(t *testing.T) {
	if !QuotaReadable() {
		t.Skip("quota is read on Linux only")
	}
	var mu sync.Mutex
	running := map[string][]RunningJob{}
	seam(t, &runningJobs, func() (map[string][]RunningJob, error) {
		mu.Lock()
		defer mu.Unlock()
		return running, nil
	})

	for _, tc := range []struct {
		name         string
		aWeekStarted bool
		wantBPrimed  bool
	}{
		{"probe discovers failed a actually started its week: b held", true, false},
		{"control: probe confirms a still unstarted: b primes", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := poolWith(t) // a (prio 0) and b (prio 1), both unstarted & due
			now := t0
			clock := func() time.Time { return now }

			// Attempt 1 on a fails at t0.
			if acct, ran, err := store.PrimeNext(context.Background(), gemini.QuotaGroupGemini, clock, nil, func(context.Context, string, string) error {
				return errors.New("timed out after sending prompt")
			}); !ran || err == nil || acct != "a" {
				t.Fatalf("a prime: acct=%q ran=%v err=%v", acct, ran, err)
			}

			// Immediately after a's failure (within failureGuard, no probe): b must NOT prime.
			now = t0.Add(10 * time.Second)
			if acct, ran, err := store.PrimeNext(context.Background(), gemini.QuotaGroupGemini, clock, nil, func(_ context.Context, acct, _ string) error {
				t.Fatalf("should not prime %s in lockstep while a just failed", acct)
				return nil
			}); err != nil || ran {
				t.Fatalf("during failureGuard: acct=%q ran=%v err=%v", acct, ran, err)
			}

			// After failureGuard (while a is still waiting on its 10m retry after
			// a 2nd failure), PrimeNext probes failed a before considering b.
			now = t0.Add(2 * time.Minute)
			// Trigger a's 2nd failure so a enters 10m backoff, then advance past failureGuard.
			if acct, ran, _ := store.PrimeNext(context.Background(), gemini.QuotaGroupGemini, clock, nil, func(context.Context, string, string) error {
				return errors.New("still failing")
			}); !ran || acct != "a" {
				t.Fatalf("a retry 1: acct=%q ran=%v", acct, ran)
			}
			// Mark a exhausted at t0+2m so a won't be picked itself, then advance 11m past failureGuard.
			if err := store.Update(now, func(_ *Config, st *State) ([]Event, error) {
				acc := st.Account("a")
				gs := acc.Groups[gemini.QuotaGroupGemini]
				gs.Prime.Failures = len(primeLimits.retryDelays) + 1
				acc.Groups[gemini.QuotaGroupGemini] = gs
				st.Accounts["a"] = acc
				return nil, nil
			}); err != nil {
				t.Fatal(err)
			}
			now = t0.Add(15 * time.Minute)
			probed := []string{}
			probe := func(_ context.Context, name string, _ []string) (bool, error) {
				probed = append(probed, name)
				frac := 1.0
				reset := now.Add(WeekLength)
				if name == "a" && tc.aWeekStarted {
					frac = 0.99
					reset = t0.Add(WeekLength)
				}
				return true, store.keepReadings(name, Readings{
					Groups: map[string]GroupQuota{gemini.QuotaGroupGemini: limits(frac, reset, frac, now.Add(5*time.Hour))},
					At:     now,
				}, QuotaFromProbe, now)
			}
			primed := []string{}
			_, ran, err := store.PrimeNext(context.Background(), gemini.QuotaGroupGemini, clock, probe, func(_ context.Context, acct, _ string) error {
				primed = append(primed, acct)
				return nil
			})
			if err != nil {
				t.Fatalf("PrimeNext err=%v", err)
			}
			if len(probed) == 0 || probed[0] != "a" {
				t.Fatalf("expected failed account a to be probed first, probed=%v", probed)
			}
			if ran != tc.wantBPrimed || (tc.wantBPrimed && (len(primed) != 1 || primed[0] != "b")) {
				t.Fatalf("ran=%v primed=%v, want b primed=%v", ran, primed, tc.wantBPrimed)
			}
		})
	}

	// Running job on unstarted a blocks b from priming in lockstep;
	// control: a running job on already-running a does NOT block b.
	store := poolWith(t)
	mu.Lock()
	running["a"] = []RunningJob{{JobID: "j-start", Group: gemini.QuotaGroupGemini}}
	mu.Unlock()
	if _, ran, err := store.PrimeNext(context.Background(), gemini.QuotaGroupGemini, func() time.Time { return t0 }, nil, func(context.Context, string, string) error { return nil }); err != nil || ran {
		t.Fatalf("primed while unstarted a had running job: ran=%v err=%v", ran, err)
	}
	// Control: a already has a running week (started 84h ago), so its running job does not block b.
	if err := store.Update(t0, func(_ *Config, st *State) ([]Event, error) {
		*st = readAs(*st, "a", limits(0.8, t0.Add(WeekLength/2), 0.9, t0.Add(3*time.Hour)), t0)
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}
	if acct, ran, err := store.PrimeNext(context.Background(), gemini.QuotaGroupGemini, func() time.Time { return t0 }, nil, func(context.Context, string, string) error { return nil }); err != nil || !ran || acct != "b" {
		t.Fatalf("control running a: acct=%q ran=%v err=%v", acct, ran, err)
	}
}

// Priming errors are truncated to one short line and never copy verification
// URLs into prime.json, events.jsonl, or View (N1).
func TestPrimeErrorSanitization(t *testing.T) {
	if !QuotaReadable() {
		t.Skip("quota is read on Linux only")
	}
	seam(t, &runningJobs, func() (map[string][]RunningJob, error) { return nil, nil })

	url := "https://accounts.google.com/o/oauth2/verify?secret=topsecret123"
	if got := shortPrimeError("Google asks to verify a at " + url + "\nmore details"); got != "needs verifying" {
		t.Fatalf("verification URL sanitized to %q, want %q", got, "needs verifying")
	}
	longErr := "line one " + string(make([]byte, 0)) + "x"
	for len(longErr) < 250 {
		longErr += " word"
	}
	longErr += "\nsecond line should vanish"
	got := shortPrimeError(longErr)
	if len([]rune(got)) > 160 || got == "" {
		t.Fatalf("shortPrimeError len=%d: %q", len([]rune(got)), got)
	}
	for _, r := range got {
		if r == '\n' {
			t.Fatalf("newline survived in %q", got)
		}
	}
}

// The plan recomputes immediately when an account is added or disabled.
func TestPlanRecomputesWhenAccountAddedOrDisabled(t *testing.T) {
	if !QuotaReadable() {
		t.Skip("quota is read on Linux only")
	}
	st := readAs(State{}, "a", limits(0.8, t0.Add(WeekLength), 0.9, t0.Add(3*time.Hour)), t0)
	st = readAs(st, "b", limits(1, t0.Add(WeekLength), 1, t0.Add(5*time.Hour)), t0)

	// With 2 enabled accounts, spacing is 84h; at t0+60h b is still held.
	at := t0.Add(60 * time.Hour)
	plan2 := PlanGroup(two(), st, gemini.QuotaGroupGemini, at)
	if plan2.Accounts != 2 || plan2.Spacing != 84*time.Hour {
		t.Fatalf("2 accounts: %+v", plan2)
	}
	if b2, _ := plan2.SlotFor("b"); !b2.HeldUntil.Equal(t0.Add(84 * time.Hour)) {
		t.Fatalf("2 accounts b slot = %+v, want held until +84h", b2)
	}

	// Add account c -> 3 enabled accounts, spacing shrinks to 56h; at t0+60h
	// b's slot (t0+56h) has passed so b is no longer held.
	plan3 := PlanGroup(three(), st, gemini.QuotaGroupGemini, at)
	if plan3.Accounts != 3 || plan3.Spacing != 56*time.Hour {
		t.Fatalf("3 accounts: %+v", plan3)
	}
	if b3, _ := plan3.SlotFor("b"); !b3.HeldUntil.IsZero() || !b3.DueNow {
		t.Fatalf("3 accounts b slot = %+v, want unheld and due now", b3)
	}

	// Disable account c -> back to 2 enabled accounts, spacing returns to 84h
	// and b is held until +84h again.
	cfgDisabled := three()
	cfgDisabled.Accounts[2].Enabled = false
	planBack := PlanGroup(cfgDisabled, st, gemini.QuotaGroupGemini, at)
	if planBack.Accounts != 2 || planBack.Spacing != 84*time.Hour {
		t.Fatalf("after disable: %+v", planBack)
	}
	if bBack, _ := planBack.SlotFor("b"); !bBack.HeldUntil.Equal(t0.Add(84 * time.Hour)) {
		t.Fatalf("after disable b slot = %+v, want held until +84h", bBack)
	}
}

// Every quota reading of both windows is appended beside quota.json with a
// bounded size, and LoadReadOnly never creates or touches pool.lock.
func TestQuotaReadingHistoryBoundedAndLoadReadOnly(t *testing.T) {
	seam(t, &quotaHistoryMaxBytes, int64(2048))
	store := poolWith(t)

	for i := range 20 {
		at := t0.Add(time.Duration(i+1) * time.Minute)
		r := Readings{
			Groups: map[string]GroupQuota{
				gemini.QuotaGroupGemini: limits(1-float64(i)*0.01, t0.Add(WeekLength), 1-float64(i)*0.02, t0.Add(5*time.Hour)),
			},
			At: at,
		}
		if err := store.keepReadings("a", r, QuotaFromJob, at); err != nil {
			t.Fatal(err)
		}
	}
	history, err := store.QuotaHistory()
	if err != nil {
		t.Fatal(err)
	}
	if len(history) == 0 || len(history) >= 20 {
		t.Fatalf("history len = %d, want trimmed between 1 and 19", len(history))
	}
	last := history[len(history)-1]
	if last.Account != "a" || last.Group != gemini.QuotaGroupGemini || len(last.Windows) != 2 {
		t.Fatalf("last history entry = %+v", last)
	}
	info, err := os.Stat(filepath.Join(store.Root, "quota-history.jsonl"))
	if err != nil || info.Size() > quotaHistoryMaxBytes {
		t.Fatalf("quota-history.jsonl size = %d (cap %d), err = %v", info.Size(), quotaHistoryMaxBytes, err)
	}

	// LoadReadOnly reads a directory without creating pool.lock.
	roDir := t.TempDir()
	for _, name := range []string{"pool.json", "state.json", "quota.json"} {
		data, err := os.ReadFile(filepath.Join(store.Root, name))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(roDir, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	ro := Store{Root: roDir}
	cfg, st, err := ro.LoadReadOnly()
	if err != nil || len(cfg.Accounts) != 2 || st.Accounts["a"].Groups[gemini.QuotaGroupGemini].Quota == nil {
		t.Fatalf("LoadReadOnly: cfg=%+v st=%+v err=%v", cfg, st, err)
	}
	if _, err := os.Stat(filepath.Join(roDir, "pool.lock")); !os.IsNotExist(err) {
		t.Fatalf("LoadReadOnly created pool.lock: %v", err)
	}
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
