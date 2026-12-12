package agypool

import (
	"testing"
	"time"

	"github.com/nklisch/peeragent/internal/gemini"
)

// limits is a Gemini group read with both limits.
func limits(weekly float64, weeklyReset time.Time, five float64, fiveReset time.Time) GroupQuota {
	return GroupQuota{Windows: []Window{
		{ID: "gemini-weekly", Window: "weekly", Fraction: weekly, ResetAt: weeklyReset},
		{ID: "gemini-5h", Window: "5h", Fraction: five, ResetAt: fiveReset},
	}}
}

func readAs(st State, name string, g GroupQuota, at time.Time) State {
	return ApplyQuota(st, name, Readings{Groups: map[string]GroupQuota{gemini.QuotaGroupGemini: g}, At: at}, QuotaFromProbe, at)
}

// two is a pool of a (priority 0) and b (priority 1).
func two() Config {
	return Config{Accounts: []Account{
		{Name: "a", Priority: 0, Enabled: true, Automatic: true},
		{Name: "b", Priority: 1, Enabled: true, Automatic: true},
	}}
}

func TestTheAccountWhoseWeekResetsSoonestGoesFirst(t *testing.T) {
	if !QuotaReadable() {
		t.Skip("quota is read on Linux only")
	}
	day := 24 * time.Hour
	for _, tc := range []struct {
		name         string
		aWeek, bWeek time.Time
		want         string
	}{
		{"b's week resets sooner, against priority", t0.Add(5 * day), t0.Add(2 * day), "b"},
		{"control: a's week resets sooner", t0.Add(2 * day), t0.Add(5 * day), "a"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := readAs(State{}, "a", limits(0.8, tc.aWeek, 0.9, t0.Add(3*time.Hour)), t0)
			st = readAs(st, "b", limits(0.8, tc.bWeek, 0.9, t0.Add(3*time.Hour)), t0)
			// Every job stays on the first in order: it is the active account.
			for job := range 3 {
				var d Decision
				st, d = take(t, two(), st, Request{Model: neon}, t0.Add(time.Duration(job)*time.Minute))
				if d.Account != tc.want {
					t.Fatalf("job %d took %+v", job, d)
				}
			}
			if st.Active[gemini.QuotaGroupGemini] != tc.want {
				t.Fatalf("active %q", st.Active[gemini.QuotaGroupGemini])
			}
		})
	}
}

func TestAFiveHourLimitOnlyStepsAroundAnAccount(t *testing.T) {
	if !QuotaReadable() {
		t.Skip("quota is read on Linux only")
	}
	day := 24 * time.Hour
	fiveReset := t0.Add(5 * time.Minute)
	for _, tc := range []struct {
		name string
		five float64
		want string
	}{
		{"a's 5-hour limit empty", 0, "b"},
		{"a's 5-hour limit below the threshold", quotaLimits.low / 2, "b"},
		{"control: a's 5-hour limit has room", 0.5, "a"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// a's week resets sooner, so a goes first while it can.
			st := readAs(State{}, "a", limits(0.6, t0.Add(2*day), tc.five, fiveReset), t0)
			st = readAs(st, "b", limits(0.9, t0.Add(5*day), 0.9, t0.Add(4*time.Hour)), t0)
			st, d := take(t, two(), st, Request{Model: neon}, t0.Add(time.Minute))
			if d.Account != tc.want {
				t.Fatalf("took %+v", d)
			}
			// Once a's 5-hour limit refills, while the reading is still fresh,
			// new jobs return to a.
			after := fiveReset.Add(time.Minute)
			if _, back := take(t, two(), st, Request{Model: neon}, after); back.Account != "a" {
				t.Fatalf("after a's 5-hour reset: %+v", back)
			}
		})
	}
}

func TestAnEmptyWeekHoldsUntilItsReset(t *testing.T) {
	if !QuotaReadable() {
		t.Skip("quota is read on Linux only")
	}
	day := 24 * time.Hour
	for _, tc := range []struct {
		name   string
		weekly float64
		want   string
	}{
		{"a's weekly limit at 0", 0, "b"},
		{"control: a's weekly limit has room", 0.4, "a"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := readAs(State{}, "a", limits(tc.weekly, t0.Add(2*day), 0.9, t0.Add(3*time.Hour)), t0)
			st = readAs(st, "b", limits(0.9, t0.Add(5*day), 0.9, t0.Add(3*time.Hour)), t0)
			if d := Choose(two(), st, Request{Model: neon}, t0.Add(time.Minute)); d.Account != tc.want {
				t.Fatalf("took %+v", d)
			}
			if tc.weekly == 0 {
				d := Choose(two(), st, Request{Model: neon, Only: "a"}, t0.Add(time.Minute))
				if d.Refusal == nil || !d.Refusal.ResetsAt.Equal(t0.Add(time.Minute)) {
					t.Fatalf("pinned to a: %+v", d)
				}
			}
		})
	}
	// Both limits empty: held until the later reset.
	st := readAs(State{}, "a", limits(0, t0.Add(2*day), 0, t0.Add(3*time.Hour)), t0)
	if until := st.Account("a").HoldUntil(Spec, gemini.QuotaGroupGemini, t0.Add(time.Minute)); !until.Equal(t0.Add(2 * day)) {
		t.Fatalf("held until %v", until)
	}
}

func TestUnknownWeeklyResetsFallBackToPriority(t *testing.T) {
	if !QuotaReadable() {
		t.Skip("quota is read on Linux only")
	}
	day := 24 * time.Hour
	// Neither read, or both weeks unused (a full week's reset is a week from
	// now and says nothing): priority decides, a first.
	unread := State{}
	unused := readAs(readAs(State{}, "a", limits(1, t0.Add(7*day), 1, t0.Add(5*time.Hour)), t0), "b", limits(1, t0.Add(7*day), 1, t0.Add(5*time.Hour)), t0)
	for name, st := range map[string]State{"unread": unread, "unused": unused} {
		if d := Choose(two(), st, Request{Model: neon}, t0.Add(time.Minute)); d.Account != "a" {
			t.Fatalf("%s: took %+v", name, d)
		}
	}
	// Control: a known weekly reset goes before an unknown one, against
	// priority.
	known := readAs(State{}, "b", limits(0.7, t0.Add(6*day), 0.9, t0.Add(3*time.Hour)), t0)
	if d := Choose(two(), known, Request{Model: neon}, t0.Add(time.Minute)); d.Account != "b" {
		t.Fatalf("known before unknown: %+v", d)
	}
}

func TestAWeeklyLimitIsDrainedBeforeTheAccountHandsOn(t *testing.T) {
	if !QuotaReadable() {
		t.Skip("quota is read on Linux only")
	}
	day := 24 * time.Hour
	for _, tc := range []struct {
		name         string
		weekly, five float64
		want         string
	}{
		{"a's weekly limit nearly spent, its 5-hour limit roomy: a is drained", 0.05, 0.9, "a"},
		{"a's weekly limit spent: b", 0, 0.9, "b"},
		{"control: a's 5-hour limit below the threshold: b", 0.6, quotaLimits.low / 2, "b"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := readAs(State{}, "a", limits(tc.weekly, t0.Add(2*day), tc.five, t0.Add(4*time.Hour)), t0)
			st = readAs(st, "b", limits(0.9, t0.Add(5*day), 0.9, t0.Add(4*time.Hour)), t0)
			st.Active = map[string]string{gemini.QuotaGroupGemini: "a"}
			if d := Choose(two(), st, Request{Model: neon}, t0.Add(time.Minute)); d.Account != tc.want {
				t.Fatalf("took %+v, want %s", d, tc.want)
			}
		})
	}
}
