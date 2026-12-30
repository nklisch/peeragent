package agypool

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nklisch/peeragent/internal/gemini"
)

// fakeUsage is agy's /usage answer in its 1.6 form: Gemini with its weekly
// limit at geminiWeekly percent and its 5-hour limit at geminiFive,
// Claude/GPT at 30% weekly and its 5-hour limit spent, and a group that fits
// neither. Resets print to the minute in UTC.
func fakeUsage(geminiWeekly, geminiFive int, weekly, five time.Time) string {
	at := func(t time.Time) string { return t.UTC().Format("2006-01-02 15:04 MST") }
	return fmt.Sprintf(`### Session
- Context: 0 / 1048576 tokens (0%%)
- Total tokens: 0

### Quota
- **Gemini Models**
  - Weekly Limit Remaining: %d%% (resets %s)
  - Five Hour Limit Remaining: %d%% (resets %s)
- **Claude and GPT models**
  - Weekly Limit Remaining: 30%% (resets %s)
  - Five Hour Limit Remaining: 0%% (resets %s)
- **Something New**
  - Weekly Limit Remaining: 100%%
`, geminiWeekly, at(weekly), geminiFive, at(five), at(weekly), at(five))
}

// answers is a running agy whose /usage answers text, counting the reads.
func answers(text string, asked *atomic.Int32) gemini.ReadUsage {
	return func(context.Context) (gemini.Usage, error) {
		if asked != nil {
			asked.Add(1)
		}
		return gemini.Usage{Text: text, Version: "1.6.1"}, nil
	}
}

func fixture(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "usage", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// The replies agy 1.6 gave on pool accounts read as the pool keeps them.
func TestParseUsageReadsAgysReplies(t *testing.T) {
	at := func(text string) time.Time {
		t.Helper()
		v, err := time.Parse("2006-01-02 15:04 MST", text)
		if err != nil {
			t.Fatal(err)
		}
		return v.UTC()
	}
	both, err := ParseUsage(fixture(t, "both-groups-reading.txt"), time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	g := both.Groups[gemini.QuotaGroupGemini].Windows
	if len(g) != 2 || g[0].Window != "weekly" || g[0].Fraction != 0.65 || !g[0].ResetAt.Equal(at("2026-12-26 03:02 UTC")) || g[1].Window != "5h" || g[1].Fraction != 0.63 || !g[1].ResetAt.Equal(at("2026-12-19 18:02 UTC")) {
		t.Fatalf("gemini %+v", g)
	}
	// A full limit names no reset: it has not started.
	if p := both.Groups[gemini.QuotaGroupNonGoogle].Windows; len(p) != 2 || p[0].Fraction != 1 || !p[0].ResetAt.IsZero() || p[1].Window != "5h" {
		t.Fatalf("claude/gpt %+v", p)
	}
	// A disabled limit is left out; a spent group reads 0.
	spent, err := ParseUsage(fixture(t, "spent-and-disabled.txt"), time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	for _, group := range Groups {
		if w := spent.Groups[group].Windows; len(w) != 1 || w[0].Window != "weekly" || w[0].Fraction != 0 || w[0].ResetAt.IsZero() {
			t.Fatalf("%s %+v", group, w)
		}
	}
	mixed, err := ParseUsage(fixture(t, "mixed-resets.txt"), time.UTC)
	if err != nil || len(mixed.Groups[gemini.QuotaGroupGemini].Windows) != 2 || len(mixed.Groups[gemini.QuotaGroupNonGoogle].Windows) != 2 {
		t.Fatalf("mixed %+v %v", mixed, err)
	}
	// A reset in agy's local zone reads by its abbreviation in that zone.
	denver, err := time.LoadLocation("America/Denver")
	if err != nil {
		t.Skip("no zone database")
	}
	local, err := ParseUsage(fixture(t, "local-zone-after-turn.txt"), denver)
	if err != nil {
		t.Fatal(err)
	}
	if w := local.Groups[gemini.QuotaGroupGemini].Windows; len(w) != 2 || w[0].Fraction != 0.64 || !w[0].ResetAt.Equal(at("2026-12-26 03:02 UTC")) {
		t.Fatalf("local %+v", w)
	}
}

// Count buckets, unavailable limits, a group that fits neither, and text
// that no longer reads.
func TestParseUsageReadsEveryFormAndRefusesTheRest(t *testing.T) {
	text := "### Quota\n- **Gemini Models**\n  - Daily Limit Remaining: 12 remaining (resets 2026-12-20 00:00 UTC)\n  - Five Hour Limit Remaining: 0 remaining\n  - Weekly Limit Remaining: Quota info unavailable\n- **Claude and GPT models**\n  - Quota info unavailable\n- **Something New**\n  - Weekly Limit Remaining: 50%\n"
	r, err := ParseUsage(text, time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	if w := r.Groups[gemini.QuotaGroupGemini].Windows; len(w) != 2 || w[0].Fraction != 1 || *w[0].Amount != 12 || w[1].Fraction != 0 || *w[1].Amount != 0 {
		t.Fatalf("counts %+v", w)
	}
	if _, ok := r.Groups[gemini.QuotaGroupNonGoogle]; ok || len(r.Unknown) != 1 || r.Unknown[0] != "Something New" {
		t.Fatalf("groups %+v unknown %q", r.Groups, r.Unknown)
	}
	if _, err := ParseUsage("### Quota\n- **Gemini Models**\n  - Quota info unavailable\n", time.UTC); err != errNoQuota {
		t.Fatalf("no reading yet: %v", err)
	}
	for _, broken := range []string{
		"Usage is not available in this version",
		"### Quota\n- **Gemini Models**\n  - Weekly Limit Remaining: plenty\n",
		"### Quota\n- **Gemini Models**\n  - Weekly Limit Remaining: 50% (resets next Tuesday)\n",
		"### Quota\n- **Gemini Models**\n  - Weekly Limit Remaining: 50% (resets 2026-12-20 00:00 XYZT)\n",
	} {
		if _, err := ParseUsage(broken, time.UTC); err != errUnreadable {
			t.Fatalf("%q: %v", broken, err)
		}
	}
}

// An answer that no longer reads is recorded once per agy version, and the
// read records nothing else.
func TestAnUnreadableAnswerIsNotedOncePerVersion(t *testing.T) {
	store := poolWith(t)
	port := JobPort{Store: store}
	read := func(version string) gemini.ReadUsage {
		return func(context.Context) (gemini.Usage, error) {
			return gemini.Usage{Text: "Usage moved elsewhere", Version: version}, nil
		}
	}
	for _, version := range []string{"1.7.0", "1.7.0", "1.7.1"} {
		port.WatchQuota(context.Background(), "a", read(version))(true)
	}
	events, _ := store.Events()
	var noted []string
	for _, event := range events {
		if event.Kind == EventUsageUnreadable {
			noted = append(noted, event.Text)
		}
	}
	if len(noted) != 2 || !strings.Contains(noted[0], "1.7.0") || !strings.Contains(noted[1], "1.7.1") {
		t.Fatalf("noted %q", noted)
	}
	_, st, _ := store.Load()
	if q := st.Accounts["a"].Groups[gemini.QuotaGroupGemini].Quota; q != nil {
		t.Fatalf("an unreadable answer was kept: %+v", q)
	}
}

func dryAt(fraction float64, reset, read time.Time) State {
	st := State{}
	return ApplyQuota(st, "a", Readings{Groups: map[string]GroupQuota{gemini.QuotaGroupGemini: fiveHour(fraction, reset)}}, QuotaFromJob, read)
}

func TestAnEmptyReadingHoldsUntilItsResetWhileFresh(t *testing.T) {
	cfg := three()
	reset := t0.Add(2 * time.Hour)
	st := dryAt(0, reset, t0)
	if d := Choose(cfg, st, Request{Model: neon}, t0.Add(time.Minute)); d.Account != "b" {
		t.Fatalf("took %+v, want b while a reads empty", d)
	}
	if d := Choose(cfg, st, Request{Model: neon, Only: "a"}, t0.Add(time.Minute)); d.Refusal == nil || d.Refusal.Kind != gemini.KindQuota || !d.Refusal.ResetsAt.Equal(t0.Add(time.Minute)) {
		t.Fatalf("pinned to an empty account: %+v", d)
	}
	// With a stated reset date, an empty reading stays spent even past Fresh,
	// until the reset passes (or a newer reading shows room).
	if d := Choose(cfg, st, Request{Model: neon}, t0.Add(quotaLimits.fresh+time.Minute)); d.Account != "b" {
		t.Fatalf("stale empty reading with reset dropped hold: %+v", d)
	}
	if d := Choose(cfg, st, Request{Model: neon}, reset); d.Account != "a" {
		t.Fatalf("after reset passed, a stayed held: %+v", d)
	}
	// Control: an empty reading with no stated reset still expires once stale.
	undated := dryAt(0, time.Time{}, t0)
	if d := Choose(cfg, undated, Request{Model: neon}, t0.Add(quotaLimits.fresh+time.Minute)); d.Account != "a" {
		t.Fatalf("stale undated reading held: %+v", d)
	}
	// Its reset is a reset agy named.
	if got, ok := NextReset(st.Accounts["a"].Groups[gemini.QuotaGroupGemini].Resets, t0); !ok || !got.Equal(reset) {
		t.Fatalf("next reset %v %v", got, ok)
	}
	// An unused window's reset is a window from now, not kept.
	full := dryAt(1, reset, t0)
	if resets := full.Accounts["a"].Groups[gemini.QuotaGroupGemini].Resets; len(resets) != 0 {
		t.Fatalf("kept a full window's reset: %v", resets)
	}
}

func TestTheActiveAccountMovesOnBeforeItRunsDry(t *testing.T) {
	cfg := three()
	st := dryAt(quotaLimits.low/2, t0.Add(time.Hour), t0)
	st.Active = map[string]string{gemini.QuotaGroupGemini: "a"}
	st, d := take(t, cfg, st, Request{Model: neon}, t0.Add(time.Minute))
	if d.Account != "b" || d.Reason != ReasonNext || d.From != "a" || d.Why == "" {
		t.Fatalf("low active kept: %+v", d)
	}
	// Control: above the threshold the active account stays.
	ok := dryAt(quotaLimits.low*2, t0.Add(time.Hour), t0)
	ok.Active = map[string]string{gemini.QuotaGroupGemini: "a"}
	if d := Choose(cfg, ok, Request{Model: neon}, t0.Add(time.Minute)); d.Account != "a" {
		t.Fatalf("roomy active left: %+v", d)
	}
	// With every candidate at its limit, automatic placement waits.
	for _, name := range []string{"b", "c"} {
		st = ApplyQuota(st, name, Readings{Groups: map[string]GroupQuota{gemini.QuotaGroupGemini: fiveHour(0.01, t0.Add(time.Hour))}}, QuotaFromProbe, t0)
	}
	st.Active[gemini.QuotaGroupGemini] = "a"
	if d := Choose(cfg, st, Request{Model: neon}, t0.Add(time.Minute)); d.Refusal == nil {
		t.Fatalf("every account low: %+v", d)
	}
}

func TestQuotaReadsKeepToTheirRates(t *testing.T) {
	st, ok := claimJobRead(State{}, "a", t0)
	if !ok {
		t.Fatal("first job read refused")
	}
	if _, ok := claimJobRead(st, "a", t0.Add(quotaLimits.jobEvery-time.Second)); ok {
		t.Fatal("a second job read within the bound")
	}
	if _, ok := claimJobRead(st, "a", t0.Add(quotaLimits.jobEvery)); !ok {
		t.Fatal("a job read after the bound refused")
	}
	st, _, ok = claimProbe(State{}, "a", Groups, t0)
	if !ok {
		t.Fatal("first probe refused")
	}
	if _, _, ok := claimProbe(st, "a", Groups, t0.Add(quotaLimits.probeEvery-time.Second)); ok {
		t.Fatal("a second probe within the bound")
	}
	if _, _, ok := claimProbe(st, "a", Groups, t0.Add(quotaLimits.probeEvery)); !ok {
		t.Fatal("a probe after the bound refused")
	}
	// A fresh reading from a job leaves nothing to probe.
	read := dryAt(0.5, t0.Add(time.Hour), t0)
	if probeDue(read, "a", []string{gemini.QuotaGroupGemini}, t0.Add(time.Minute)) {
		t.Fatal("probe due with a fresh reading")
	}
}

// poolWith makes a store with accounts a and b.
func poolWith(t *testing.T) Store {
	t.Helper()
	store := New(t.TempDir())
	if err := store.Update(time.Now(), func(cfg *Config, _ *State) ([]Event, error) {
		*cfg = Config{Accounts: []Account{{Name: "a", Enabled: true, Automatic: true}, {Name: "b", Priority: 1, Enabled: true, Automatic: true}}}
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}
	return store
}

func seam[T any](t *testing.T, at *T, value T) {
	t.Helper()
	old := *at
	*at = value
	t.Cleanup(func() { *at = old })
}

func TestProbingAnIdleAccountReadsItOnce(t *testing.T) {
	store := poolWith(t)
	reset := time.Now().Add(2 * time.Hour).Truncate(time.Minute)
	var asked atomic.Int32
	text := fakeUsage(50, 7, reset.Add(2*24*time.Hour), reset)
	var probes atomic.Int32
	seam(t, &runningJobs, func() (map[string][]RunningJob, error) { return map[string][]RunningJob{"b": {{JobID: "j"}}}, nil })
	seam(t, &probeAgy, func(ctx context.Context, _ string, during func(context.Context, gemini.ReadUsage)) gemini.Outcome {
		probes.Add(1)
		during(ctx, answers(text, &asked))
		return gemini.Outcome{Kind: gemini.KindSuccess}
	})
	for i := range 2 {
		probed, err := store.ProbeQuota(context.Background(), "a")
		if err != nil || probed != (i == 0) {
			t.Fatalf("probe %d: %v %v", i, probed, err)
		}
	}
	// b has a job running: its job's agy reads it.
	if probed, _ := store.ProbeQuota(context.Background(), "b"); probed {
		t.Fatal("probed an account with a job running")
	}
	if probes.Load() != 1 || asked.Load() != 1 {
		t.Fatalf("probes %d, asked %d", probes.Load(), asked.Load())
	}
	cfg, st, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	q := st.Accounts["a"].Groups[gemini.QuotaGroupGemini].Quota
	if q == nil || len(q.Windows) != 2 || q.Windows[1].Fraction != 0.07 || !q.Windows[1].ResetAt.Equal(reset) || q.Source != QuotaFromProbe {
		t.Fatalf("reading %+v", q)
	}
	// Below the threshold, the active account a gives way to b.
	st.Active = map[string]string{gemini.QuotaGroupGemini: "a"}
	if d := Choose(cfg, st, Request{Model: neon}, time.Now()); d.Account != "b" {
		t.Fatalf("chose %+v", d)
	}
	// The unknown model is logged once, however often it is read.
	if err := store.keepReadings("a", Readings{Groups: map[string]GroupQuota{}, Unknown: []string{"Something New"}}, QuotaFromJob, time.Now()); err != nil {
		t.Fatal(err)
	}
	events, _ := store.Events()
	logged := 0
	for _, event := range events {
		if event.Kind == EventUnknownModel {
			logged++
		}
	}
	if logged != 1 {
		t.Fatalf("unknown model logged %d times", logged)
	}
}

func TestAJobsAgyIsReadAsTheAttemptEnds(t *testing.T) {
	store := poolWith(t)
	var reads atomic.Int32
	seam(t, &readAgyQuota, func(context.Context, gemini.ReadUsage) (Readings, error) {
		reads.Add(1)
		return Readings{Groups: map[string]GroupQuota{gemini.QuotaGroupNonGoogle: fiveHour(0.5, time.Now().Add(time.Hour))}}, nil
	})
	port := JobPort{Store: store}
	port.WatchQuota(context.Background(), "a", nil)(false)
	if reads.Load() != 0 {
		t.Fatal("a cancelled attempt was read")
	}
	done := port.WatchQuota(context.Background(), "a", nil)
	done(true)
	done(true)
	if reads.Load() != 1 {
		t.Fatalf("read %d times as the attempt ended", reads.Load())
	}
	_, st, _ := store.Load()
	if q := st.Accounts["a"].Groups[gemini.QuotaGroupNonGoogle].Quota; q == nil || q.Source != QuotaFromJob {
		t.Fatalf("reading %+v", q)
	}
}

// fiveHour is a group read with one limit, its 5-hour one.
func fiveHour(fraction float64, reset time.Time) GroupQuota {
	return GroupQuota{Windows: []Window{{ID: "gemini-5h", Window: "5h", Fraction: fraction, ResetAt: reset}}}
}
