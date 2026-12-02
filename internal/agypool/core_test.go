package agypool

import (
	"strings"
	"testing"
	"time"

	"github.com/nklisch/peeragent/internal/gemini"
)

const (
	neon   = "gemini-4-neon"
	carbon = "gemini-4-carbon"
	opus   = "claude-opus-5-5"
)

var t0 = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

func three() Config {
	return Config{Accounts: []Account{
		{Name: "a", Priority: 0, Enabled: true, Automatic: true},
		{Name: "b", Priority: 1, Enabled: true, Automatic: true},
		{Name: "c", Priority: 2, Enabled: true, Automatic: true},
	}}
}

// take chooses and applies, as a job's attempt does under the lock.
func take(t *testing.T, cfg Config, st State, req Request, now time.Time) (State, Decision) {
	t.Helper()
	decision := Choose(cfg, st, req, now)
	st, _ = Take(st, req.Model, decision, "job", now)
	return st, decision
}

func quota(model string, until time.Time) gemini.Outcome {
	return gemini.Outcome{Kind: gemini.KindQuota, Message: "Individual quota reached. Resets in 4h0m0s.", ResetsAt: until, ResetFrom: gemini.ResetFromStop, QuotaGroup: gemini.QuotaGroup(model)}
}

func TestEveryJobOfAGroupTakesItsActiveAccount(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(State) State
		want  string
	}{
		{"active", func(st State) State { return st }, "a"},
		// Control: with a turned away the same four jobs go elsewhere.
		{"control: a cooling", func(st State) State {
			st, _ = Observe(st, "a", neon, gemini.Outcome{Kind: gemini.KindBusy, RetryDelay: time.Hour}, "", t0)
			return st
		}, "b"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, st := three(), tc.setup(State{})
			for job := range 4 {
				var decision Decision
				st, decision = take(t, cfg, st, Request{Model: neon}, t0.Add(time.Duration(job)*time.Second))
				if decision.Account != tc.want {
					t.Fatalf("job %d took %q (%s), want %q", job, decision.Account, decision.Reason, tc.want)
				}
			}
			if st.Active[gemini.QuotaGroupGemini] != tc.want {
				t.Fatalf("active %q", st.Active[gemini.QuotaGroupGemini])
			}
		})
	}
}

// withResets gives an account Gemini resets.
func withResets(st State, account string, resets ...Reset) State {
	st = st.clone()
	state := st.account(account)
	group := state.Groups[gemini.QuotaGroupGemini]
	group.Resets = resets
	state.Groups[gemini.QuotaGroupGemini] = group
	st.Accounts[account] = state
	return st
}

func TestASpentGroupMovesToTheSoonestKnownReset(t *testing.T) {
	week := 7 * 24 * time.Hour
	// Three resets a week apart, all past: c's next is carried to t0+1d.
	weekly := []Reset{
		{At: t0.Add(-3*week + 24*time.Hour), Told: t0.Add(-3*week - 48*time.Hour)},
		{At: t0.Add(-2*week + 24*time.Hour), Told: t0.Add(-2*week - 48*time.Hour)},
		{At: t0.Add(-week + 24*time.Hour), Told: t0.Add(-week)},
	}
	for _, tc := range []struct {
		name   string
		resets []Reset
		want   string
	}{
		{"carried forward", weekly, "c"},
		// Control: told once, the reset has passed and nothing carries it.
		{"control: told once", weekly[2:], "b"},
		// Control: two dates show no period; they may lie cycles apart.
		{"control: two dates", weekly[1:], "b"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := three()
			active := State{Active: map[string]string{gemini.QuotaGroupGemini: "a"}}
			st, first := take(t, cfg, withResets(active, "c", tc.resets...), Request{Model: neon}, t0)
			if first.Account != "a" || first.Reason != ReasonActive {
				t.Fatalf("first took %+v", first)
			}
			st, _ = Observe(st, "a", neon, quota(neon, t0.Add(4*time.Hour)), "job", t0)
			// A new job, and a job failing over from a, both go to the same account.
			if failover := Choose(cfg, st, Request{Model: neon, Tried: []string{"a"}}, t0); failover.Account != tc.want {
				t.Fatalf("failover took %q, want %q", failover.Account, tc.want)
			}
			st, next := take(t, cfg, st, Request{Model: neon}, t0.Add(time.Minute))
			if next.Account != tc.want || next.Reason != ReasonNext || next.From != "a" || st.Active[gemini.QuotaGroupGemini] != tc.want {
				t.Fatalf("next %+v active %q, want %q", next, st.Active[gemini.QuotaGroupGemini], tc.want)
			}

			// a's hold ends; it does not take the group back from the account
			// now active while that one has room.
			later := t0.Add(5 * time.Hour)
			if back := Choose(cfg, st, Request{Model: neon}, later); back.Account != tc.want || back.Reason != ReasonActive {
				t.Fatalf("after a's hold: %+v", back)
			}
			// Control: once the active one stops being a candidate, a rejoins.
			st, _ = Observe(st, tc.want, neon, quota(neon, later.Add(time.Hour)), "job", later)
			if back := Choose(cfg, st, Request{Model: neon}, later); back.Account != "a" {
				t.Fatalf("active spent, then %+v", back)
			}
		})
	}
}

func TestNextResetCarriesAToldResetForwardByItsPeriod(t *testing.T) {
	hour := time.Hour
	for _, tc := range []struct {
		name   string
		resets []Reset
		want   time.Time
		known  bool
	}{
		{"told and ahead", []Reset{{At: t0.Add(hour), Told: t0}}, t0.Add(hour), true},
		{"told once, passed", []Reset{{At: t0.Add(-hour), Told: t0.Add(-2 * hour)}}, time.Time{}, false},
		{"seen thrice: carried by the period", []Reset{
			{At: t0.Add(-16 * hour), Told: t0.Add(-18 * hour)},
			{At: t0.Add(-11 * hour), Told: t0.Add(-13 * hour)},
			{At: t0.Add(-6 * hour), Told: t0.Add(-8 * hour)},
		}, t0.Add(4 * hour), true},
		// Control: two dates may be cycles apart or in different windows.
		{"control: two dates", []Reset{
			{At: t0.Add(-11 * hour), Told: t0.Add(-13 * hour)},
			{At: t0.Add(-6 * hour), Told: t0.Add(-8 * hour)},
		}, time.Time{}, false},
		// Control: gaps that disagree (a five-day window, then a short one).
		{"control: mixed windows", []Reset{
			{At: t0.Add(-6 * 24 * hour), Told: t0.Add(-11 * 24 * hour)},
			{At: t0.Add(-27 * hour), Told: t0.Add(-32 * hour)},
			{At: t0.Add(-6 * hour), Told: t0.Add(-8 * hour)},
		}, time.Time{}, false},
		// Control: two resets closer together than the later was told ahead
		// belong to no one period.
		{"control: no period", []Reset{
			{At: t0.Add(-7 * hour), Told: t0.Add(-8 * hour)},
			{At: t0.Add(-6 * hour), Told: t0.Add(-9 * hour)},
		}, time.Time{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, known := NextReset(tc.resets, t0)
			if known != tc.known || !got.Equal(tc.want) {
				t.Fatalf("NextReset = %v %v, want %v %v", got, known, tc.want, tc.known)
			}
		})
	}
	// The same reset told by several stops is kept once, with its earliest
	// telling.
	resets := addReset(nil, Reset{At: t0.Add(hour), Told: t0})
	resets = addReset(resets, Reset{At: t0.Add(hour + time.Minute), Told: t0.Add(time.Minute)})
	if len(resets) != 1 || !resets[0].Told.Equal(t0) {
		t.Fatalf("resets %v", resets)
	}
	if resets = addReset(resets, Reset{At: t0.Add(6 * hour), Told: t0.Add(5 * hour)}); len(resets) != 2 {
		t.Fatalf("control: a later reset is kept: %v", resets)
	}
}

func TestAHoldCoversItsQuotaGroupUntilItsTime(t *testing.T) {
	cfg := Config{Accounts: []Account{{Name: "a", Enabled: true, Automatic: true}}}
	st, events := Observe(State{}, "a", neon, quota(neon, t0.Add(time.Hour)), "job", t0)
	if len(events) != 1 || events[0].Kind != EventHeld || events[0].Group != gemini.QuotaGroupGemini {
		t.Fatalf("events %+v", events)
	}
	for _, tc := range []struct {
		model string
		at    time.Time
		want  string
	}{
		{neon, t0, ""},
		{carbon, t0, ""}, // one Gemini group
		{opus, t0, "a"},  // the non-Google group is apart
		{carbon, t0.Add(time.Hour), "a"},
	} {
		if got := Choose(cfg, st, Request{Model: tc.model}, tc.at).Account; got != tc.want {
			t.Fatalf("%s at %v: %q, want %q", tc.model, tc.at, got, tc.want)
		}
	}
	// Control: an Opus stop holds only the non-Google group.
	st, _ = Observe(State{}, "a", opus, quota(opus, t0.Add(time.Hour)), "job", t0)
	if Choose(cfg, st, Request{Model: neon}, t0).Account != "a" || Choose(cfg, st, Request{Model: opus}, t0).Account != "" {
		t.Fatal("an Opus hold reached the Gemini group")
	}
}

func TestCooldownHonoursTheRetryUpToACapAndDoublesWithoutOne(t *testing.T) {
	busy := func(retry time.Duration) gemini.Outcome {
		return gemini.Outcome{Kind: gemini.KindBusy, Message: "overloaded", RetryDelay: retry}
	}
	wait := func(st State) time.Duration { return st.Accounts["a"].CooldownUntil.Sub(t0) }
	st, _ := Observe(State{}, "a", neon, busy(10*time.Minute), "", t0)
	if wait(st) != 10*time.Minute || st.Accounts["a"].Streak != 0 {
		t.Fatalf("explicit retry: %v streak %d", wait(st), st.Accounts["a"].Streak)
	}
	if st, _ = Observe(State{}, "a", neon, busy(2*time.Hour), "", t0); wait(st) != 30*time.Minute {
		t.Fatalf("capped retry: %v", wait(st))
	}
	st = State{}
	var waits []time.Duration
	for range 8 {
		st, _ = Observe(st, "a", neon, busy(0), "", t0)
		waits = append(waits, wait(st))
	}
	want := []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 16 * time.Minute, 30 * time.Minute, 30 * time.Minute}
	for i := range want {
		if waits[i] != want[i] {
			t.Fatalf("waits %v, want %v", waits, want)
		}
	}
	later := t0.Add(time.Hour)
	st, _ = Observe(st, "a", neon, gemini.Outcome{Kind: gemini.KindSuccess}, "", later)
	if st, _ = Observe(st, "a", neon, busy(0), "", later); st.Accounts["a"].CooldownUntil.Sub(later) != 30*time.Second {
		t.Fatalf("after a success: %v", st.Accounts["a"].CooldownUntil.Sub(later))
	}
	// Control: a cooling account is passed over until its time.
	cfg := Config{Accounts: []Account{{Name: "a", Enabled: true, Automatic: true}}}
	if Choose(cfg, st, Request{Model: neon}, later).Account != "" || Choose(cfg, st, Request{Model: neon}, later.Add(30*time.Second)).Account != "a" {
		t.Fatal("cooldown not kept to its time")
	}
}

func TestSignInAndVerificationExcludeAnAccountUntilLogin(t *testing.T) {
	cfg := three()
	for _, outcome := range []gemini.Outcome{
		{Kind: gemini.KindSignIn, Message: "Authentication required"},
		{Kind: gemini.KindVerification, VerificationURL: "https://accounts.google.com/verify"},
	} {
		st, _ := Observe(State{}, "a", neon, outcome, "", t0)
		if got := Choose(cfg, st, Request{Model: opus}, t0.Add(24*time.Hour)).Account; got != "b" {
			t.Fatalf("%s: chose %q", outcome.Kind, got)
		}
		// Control: login clears it.
		if got := Choose(cfg, SignedIn(st, "a"), Request{Model: opus}, t0).Account; got != "a" {
			t.Fatalf("%s after login: chose %q", outcome.Kind, got)
		}
	}
}

func TestAManualAccountIsChosenOnlyByName(t *testing.T) {
	cfg := Config{Accounts: []Account{{Name: "a", Enabled: true, Automatic: true}, {Name: "m", Enabled: true}}}
	st, _ := Observe(State{}, "a", neon, quota(neon, t0.Add(time.Hour)), "", t0)
	if d := Choose(cfg, st, Request{Model: neon}, t0); d.Account != "" || d.Refusal == nil || d.Refusal.Kind != gemini.KindQuota {
		t.Fatalf("unpinned: %+v", d)
	}
	if d := Choose(cfg, st, Request{Model: neon, Only: "m"}, t0); d.Account != "m" || d.Reason != ReasonPinned {
		t.Fatalf("pinned: %+v", d)
	}
	// Control: the same account made automatic is chosen unpinned.
	cfg.Accounts[1].Automatic = true
	if d := Choose(cfg, st, Request{Model: neon}, t0); d.Account != "m" {
		t.Fatalf("automatic: %+v", d)
	}
}

func TestAPinnedAccountWithoutRoomStopsWithoutASubstitute(t *testing.T) {
	cfg := three()
	st, _ := Observe(State{}, "b", neon, quota(neon, t0.Add(time.Hour)), "", t0)
	d := Choose(cfg, st, Request{Model: neon, Only: "b"}, t0)
	if d.Refusal == nil || d.Refusal.Kind != gemini.KindQuota || d.Refusal.Scope != gemini.ScopeAccount || !d.Refusal.ResetsAt.Equal(t0.Add(time.Hour)) {
		t.Fatalf("pinned and held: %+v %+v", d, d.Refusal)
	}
	// Control: unpinned, the job goes elsewhere.
	if d := Choose(cfg, st, Request{Model: neon}, t0); d.Account != "a" {
		t.Fatalf("unpinned: %+v", d)
	}
}

func TestWithNoCandidateThePoolSaysWhyAndWhen(t *testing.T) {
	cfg := three()
	st := State{}
	st, _ = Observe(st, "a", neon, quota(neon, t0.Add(3*time.Hour)), "", t0)
	st, _ = Observe(st, "b", neon, quota(neon, t0.Add(10*time.Minute)), "", t0)
	st, _ = Observe(st, "b", neon, gemini.Outcome{Kind: gemini.KindBusy, RetryDelay: 2 * time.Hour}, "", t0)
	st, _ = Observe(st, "c", neon, quota(neon, t0.Add(5*time.Hour)), "", t0)
	d := Choose(cfg, st, Request{Model: neon}, t0)
	if d.Refusal == nil || d.Refusal.Kind != gemini.KindQuota || d.Refusal.Scope != gemini.ScopePool {
		t.Fatalf("all spent: %+v", d)
	}
	// b is back at the later of its hold (10m) and its cooldown (30m, the
	// cap), before a (3h) and c (5h).
	if want := t0.Add(30 * time.Minute); !d.Refusal.ResetsAt.Equal(want) {
		t.Fatalf("first back %v, want %v", d.Refusal.ResetsAt, want)
	}
	if !strings.Contains(d.Refusal.Message, "first back is b") {
		t.Fatalf("message %q", d.Refusal.Message)
	}

	// Every account not spent needs signing in: auth_required names them.
	st, _ = Observe(State{}, "a", neon, gemini.Outcome{Kind: gemini.KindSignIn}, "", t0)
	st, _ = Observe(st, "b", neon, gemini.Outcome{Kind: gemini.KindVerification, VerificationURL: "https://accounts.google.com/v"}, "", t0)
	st, _ = Observe(st, "c", neon, quota(neon, t0.Add(time.Hour)), "", t0)
	d = Choose(cfg, st, Request{Model: neon}, t0)
	if d.Refusal == nil || d.Refusal.Kind != gemini.KindSignIn ||
		!strings.Contains(d.Refusal.Message, "peeragent agy-pool login a") || !strings.Contains(d.Refusal.Message, "peeragent agy-pool login b") ||
		strings.Contains(d.Refusal.Message, "login c") {
		t.Fatalf("sign-in: %+v", d.Refusal)
	}

	// Control: only cooldowns stand in the way: capacity.
	st, _ = Observe(State{}, "a", neon, gemini.Outcome{Kind: gemini.KindBusy, RetryDelay: time.Minute}, "", t0)
	single := Config{Accounts: cfg.Accounts[:1]}
	if d = Choose(single, st, Request{Model: neon}, t0); d.Refusal == nil || d.Refusal.Kind != gemini.KindBusy || !d.Refusal.ResetsAt.Equal(t0.Add(time.Minute)) {
		t.Fatalf("cooling: %+v", d.Refusal)
	}
}

func TestANewAccountIsNamedByItsEmail(t *testing.T) {
	cfg := Config{Accounts: []Account{{Name: "nathan", Email: "nathan@gmail.com"}, {Name: "account1"}}}
	for _, tc := range []struct {
		email, want string
		fromEmail   bool
	}{
		{"First.Last@Example.com", "first.last", true},
		{"nathan@work.com", "nathan@work.com", true}, // the part before @ is taken
		{"", "account2", false},
		// Control: what is not an address names nothing.
		{"not-an-email", "account2", false},
	} {
		if name, fromEmail := NameFor(cfg, tc.email); name != tc.want || fromEmail != tc.fromEmail {
			t.Fatalf("NameFor(%q) = %q %v, want %q %v", tc.email, name, fromEmail, tc.want, tc.fromEmail)
		}
	}
	if account, ok := cfg.WithEmail("Nathan@Gmail.com"); !ok || account.Name != "nathan" {
		t.Fatalf("WithEmail: %+v %v", account, ok)
	}
	for _, name := range []string{"../x", "a/b", ".hidden", "x.", "a..b"} {
		if ValidName(name) {
			t.Fatalf("%q passed as a name", name)
		}
	}
}

// Jobs on one account stop together and report in either order: the later
// live deadline stands, with its own reason.
func TestParallelStopsKeepTheLaterDeadline(t *testing.T) {
	long := gemini.Outcome{Kind: gemini.KindBusy, Message: "retry in 30m", RetryDelay: 30 * time.Minute}
	short := gemini.Outcome{Kind: gemini.KindBusy, Message: "retry in 30s", RetryDelay: 30 * time.Second}
	noDelay := gemini.Outcome{Kind: gemini.KindBusy, Message: "overloaded"}
	fiveDays := quota(neon, t0.Add(5*24*time.Hour))
	fiveDays.Message = "Resets in 120h0m0s."
	fallback := gemini.Outcome{Kind: gemini.KindQuota, Message: "Antigravity quota reached", ResetsAt: t0.Add(time.Hour), ResetFrom: gemini.ResetFromDefault, QuotaGroup: gemini.QuotaGroupGemini}
	for _, order := range [][2]gemini.Outcome{{long, short}, {short, long}, {long, noDelay}, {noDelay, long}} {
		st, _ := Observe(State{}, "a", neon, order[0], "j1", t0)
		st, _ = Observe(st, "a", neon, order[1], "j2", t0)
		if got := st.Accounts["a"]; !got.CooldownUntil.Equal(t0.Add(30*time.Minute)) || got.CooldownReason != "retry in 30m" {
			t.Fatalf("%s then %s: cooling until %v (%q)", order[0].Message, order[1].Message, got.CooldownUntil, got.CooldownReason)
		}
	}
	for _, order := range [][2]gemini.Outcome{{fiveDays, fallback}, {fallback, fiveDays}} {
		st, _ := Observe(State{}, "a", neon, order[0], "j1", t0)
		st, _ = Observe(st, "a", neon, order[1], "j2", t0.Add(time.Second))
		group := st.Accounts["a"].Groups[gemini.QuotaGroupGemini]
		if !group.HeldUntil.Equal(t0.Add(5*24*time.Hour)) || group.Stop != "Resets in 120h0m0s." || len(group.Resets) != 1 {
			t.Fatalf("%s then %s: %+v", order[0].Message, order[1].Message, group)
		}
	}
}

// Only a reset agy named is remembered: a default hold says nothing of when
// the quota comes back, and a reset read from agy's diagnostics does.
func TestOnlyObservedResetsAreRemembered(t *testing.T) {
	for from, kept := range map[string]bool{gemini.ResetFromStop: true, gemini.ResetFromDiagnostics: true, gemini.ResetFromDefault: false} {
		outcome := gemini.Outcome{Kind: gemini.KindQuota, ResetsAt: t0.Add(time.Hour), ResetFrom: from, QuotaGroup: gemini.QuotaGroupGemini}
		st, _ := Observe(State{}, "a", neon, outcome, "", t0)
		if got := len(st.Accounts["a"].Groups[gemini.QuotaGroupGemini].Resets) == 1; got != kept {
			t.Fatalf("%s: remembered %v", from, got)
		}
	}
}

// Resets read a little apart are one moment: priority breaks the tie.
func TestPriorityBreaksATieBetweenEqualResets(t *testing.T) {
	cfg := three()
	st := withResets(State{}, "c", Reset{At: t0.Add(time.Hour), Told: t0})
	st = withResets(st, "b", Reset{At: t0.Add(time.Hour + 3*time.Second), Told: t0})
	st, _ = Observe(st, "a", neon, quota(neon, t0.Add(4*time.Hour)), "", t0)
	if got := Choose(cfg, st, Request{Model: neon, Tried: []string{"a"}}, t0); got.Account != "b" {
		t.Fatalf("took %q, want b by priority", got.Account)
	}
}

// A pool whose held accounts all need signing in does not come back with time.
func TestHeldAndSignedOutAsksForASignIn(t *testing.T) {
	cfg := Config{Accounts: []Account{{Name: "a", Enabled: true, Automatic: true}}}
	st, _ := Observe(State{}, "a", neon, quota(neon, t0.Add(time.Hour)), "", t0)
	st, _ = Observe(st, "a", neon, gemini.Outcome{Kind: gemini.KindSignIn, Message: "Authentication required"}, "", t0)
	if refusal := Choose(cfg, st, Request{Model: neon}, t0).Refusal; refusal == nil || refusal.Kind != gemini.KindSignIn || !refusal.ResetsAt.IsZero() {
		t.Fatalf("refusal %+v", refusal)
	}
}
