package agypool

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nklisch/peeragent/internal/gemini"
)

const (
	secretName  = "Pat Secretname"
	secretEmail = "pat.secret@example.com"
)

// statusBody is a GetUserStatus answer: Gemini at geminiLeft, Opus with its
// fraction left out (none left), an orchestrator that fits no group, and the
// account fields the pool must never keep.
func statusBody(geminiLeft float64, reset time.Time) string {
	r := reset.UTC().Format(time.RFC3339)
	return fmt.Sprintf(`{"userStatus":{"name":%q,"email":%q,"profilePictureUrl":"https://example.com/p.png","planStatus":{"planInfo":{"planName":"Pro"}},
"cascadeModelConfigData":{"clientModelConfigs":[
 {"label":"Gemini 4 Neon (High)","modelOrAlias":{"model":"M1"},"quotaInfo":{"remainingFraction":%v,"resetTime":%q}},
 {"label":"Gemini 4 Carbon (Low)","modelOrAlias":{"model":"M2"},"quotaInfo":{"remainingFraction":%v,"resetTime":%q}},
 {"label":"Claude Opus 5.5 (Medium)","modelOrAlias":{"model":"M3"},"quotaInfo":{"resetTime":%q}},
 {"label":"Orchestrator (Neon)","modelOrAlias":{"model":"M4"},"quotaInfo":{"remainingFraction":1,"resetTime":%q}},
 {"label":"No quota at all","modelOrAlias":{"model":"M5"}}]}}}`,
		secretName, secretEmail, geminiLeft, r, geminiLeft+0.2, r, r, r)
}

// fakeServer is agy's language server: it answers GetUserStatus as agy does,
// and counts what it is asked.
func fakeServer(t *testing.T, tls bool, body func() string) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var asked atomic.Int32
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != statusPath || r.Header.Get("Content-Type") != "application/json" || r.Header.Get("Connect-Protocol-Version") != "1" {
			http.Error(w, "unexpected", http.StatusBadRequest)
			return
		}
		asked.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body()))
	})
	server := httptest.NewUnstartedServer(handler)
	if tls {
		server.StartTLS()
	} else {
		server.Start()
	}
	t.Cleanup(server.Close)
	return server, &asked
}

func serverPort(t *testing.T, server *httptest.Server) int {
	t.Helper()
	u, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	port, _ := strconv.Atoi(u.Port())
	return port
}

func TestParseUserStatusReadsEachGroupsLowestModel(t *testing.T) {
	reset := t0.Add(3 * time.Hour)
	readings, err := ParseUserStatus([]byte(statusBody(0.42, reset)))
	if err != nil {
		t.Fatal(err)
	}
	if got := readings.Groups[gemini.QuotaGroupGemini]; got.Fraction != 0.42 || !got.ResetAt.Equal(reset) {
		t.Fatalf("gemini %+v", got)
	}
	// A model with a reset and no fraction has none left.
	if got, ok := readings.Groups[gemini.QuotaGroupNonGoogle]; !ok || got.Fraction != 0 || !got.ResetAt.Equal(reset) {
		t.Fatalf("non-google %+v %v", got, ok)
	}
	if len(readings.Unknown) != 1 || readings.Unknown[0] != "Orchestrator (Neon)" {
		t.Fatalf("unknown %q", readings.Unknown)
	}
	if _, err := ParseUserStatus([]byte(`{"userStatus":{"email":"x@y","cascadeModelConfigData":{}}}`)); err != errNoQuota {
		t.Fatalf("an answer without quota: %v", err)
	}
	if _, err := ParseUserStatus([]byte(`{"userStatus":{"email":"` + secretEmail + `"`)); err == nil || strings.Contains(err.Error(), secretEmail) {
		t.Fatalf("a broken answer: %v", err)
	}
}

func TestReadQuotaFindsTheProcessPortsAndAsksOverHTTPOrHTTPS(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("ports are read from /proc")
	}
	reset := time.Now().Add(time.Hour)
	plain, plainAsked := fakeServer(t, false, func() string { return statusBody(0.5, reset) })
	secure, secureAsked := fakeServer(t, true, func() string { return statusBody(0.5, reset) })

	ports, err := listeningPorts(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []int{serverPort(t, plain), serverPort(t, secure)} {
		found := false
		for _, port := range ports {
			found = found || port == want
		}
		if !found {
			t.Fatalf("port %d not among %v", want, ports)
		}
	}
	for name, port := range map[string]int{"http": serverPort(t, plain), "https": serverPort(t, secure)} {
		readings, err := readStatus(context.Background(), []int{port})
		if err != nil || readings.Groups[gemini.QuotaGroupGemini].Fraction != 0.5 {
			t.Fatalf("%s: %+v %v", name, readings, err)
		}
	}
	if plainAsked.Load() != 1 || secureAsked.Load() != 1 {
		t.Fatalf("asked plain %d, secure %d", plainAsked.Load(), secureAsked.Load())
	}
	if _, err := ReadQuota(context.Background(), os.Getpid()); err != nil {
		t.Fatal(err)
	}
}

func dryAt(fraction float64, reset, read time.Time) State {
	st := State{}
	return ApplyQuota(st, "a", Readings{Groups: map[string]GroupQuota{gemini.QuotaGroupGemini: {Fraction: fraction, ResetAt: reset}}}, QuotaFromJob, read)
}

func TestAnEmptyReadingHoldsUntilItsResetWhileFresh(t *testing.T) {
	cfg := three()
	reset := t0.Add(2 * time.Hour)
	st := dryAt(0, reset, t0)
	if d := Choose(cfg, st, Request{Model: neon}, t0.Add(time.Minute)); d.Account != "b" {
		t.Fatalf("took %+v, want b while a reads empty", d)
	}
	if d := Choose(cfg, st, Request{Model: neon, Only: "a"}, t0.Add(time.Minute)); d.Refusal == nil || d.Refusal.Kind != gemini.KindQuota || !d.Refusal.ResetsAt.Equal(reset) {
		t.Fatalf("pinned to an empty account: %+v", d)
	}
	// Stale, it holds nothing: a is a candidate again, first by priority.
	if d := Choose(cfg, st, Request{Model: neon}, t0.Add(quotaLimits.fresh+time.Minute)); d.Account != "a" {
		t.Fatalf("stale reading held: %+v", d)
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
	// With every candidate low, the low active account still takes the job.
	for _, name := range []string{"b", "c"} {
		st = ApplyQuota(st, name, Readings{Groups: map[string]GroupQuota{gemini.QuotaGroupGemini: {Fraction: 0.01, ResetAt: t0.Add(time.Hour)}}}, QuotaFromProbe, t0)
	}
	st.Active[gemini.QuotaGroupGemini] = "a"
	if d := Choose(cfg, st, Request{Model: neon}, t0.Add(time.Minute)); d.Account != "a" {
		t.Fatalf("every account low: %+v", d)
	}
	// The next account is the one whose agy-named reset is soonest.
	soon := ApplyQuota(State{Active: map[string]string{gemini.QuotaGroupGemini: "a"}}, "a", Readings{Groups: map[string]GroupQuota{gemini.QuotaGroupGemini: {Fraction: 0}}}, QuotaFromJob, t0)
	soon = ApplyQuota(soon, "a", Readings{Groups: map[string]GroupQuota{gemini.QuotaGroupGemini: {Fraction: 0, ResetAt: t0.Add(5 * time.Hour)}}}, QuotaFromJob, t0)
	soon = ApplyQuota(soon, "b", Readings{Groups: map[string]GroupQuota{gemini.QuotaGroupGemini: {Fraction: 0.6, ResetAt: t0.Add(4 * time.Hour)}}}, QuotaFromProbe, t0)
	soon = ApplyQuota(soon, "c", Readings{Groups: map[string]GroupQuota{gemini.QuotaGroupGemini: {Fraction: 0.9, ResetAt: t0.Add(time.Hour)}}}, QuotaFromProbe, t0)
	if d := Choose(cfg, soon, Request{Model: neon}, t0.Add(time.Minute)); d.Account != "c" {
		t.Fatalf("next by agy's reset: %+v", d)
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
	st, ok = claimProbe(State{}, "a", Groups, t0)
	if !ok {
		t.Fatal("first probe refused")
	}
	if _, ok := claimProbe(st, "a", Groups, t0.Add(quotaLimits.probeEvery-time.Second)); ok {
		t.Fatal("a second probe within the bound")
	}
	if _, ok := claimProbe(st, "a", Groups, t0.Add(quotaLimits.probeEvery)); !ok {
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
	store := Store{Root: t.TempDir()}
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

func TestProbingAnIdleAccountReadsItOnceAndKeepsNoAccountData(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("ports are read from /proc")
	}
	store := poolWith(t)
	reset := time.Now().Add(2 * time.Hour).Truncate(time.Second)
	_, asked := fakeServer(t, true, func() string { return statusBody(0.07, reset) })
	var probes atomic.Int32
	seam(t, &runningJobs, func() (map[string][]RunningJob, error) { return map[string][]RunningJob{"b": {{JobID: "j"}}}, nil })
	seam(t, &probeAgy, func(ctx context.Context, _ string, during func(context.Context, int)) gemini.Outcome {
		probes.Add(1)
		// The language server is this process's fake.
		during(ctx, os.Getpid())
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
	if q == nil || q.Fraction != 0.07 || !q.ResetAt.Equal(reset) || q.Source != QuotaFromProbe {
		t.Fatalf("reading %+v", q)
	}
	// Below the threshold, the active account a gives way to b.
	st.Active = map[string]string{gemini.QuotaGroupGemini: "a"}
	if d := Choose(cfg, st, Request{Model: neon}, time.Now()); d.Account != "b" {
		t.Fatalf("chose %+v", d)
	}
	// The unknown model is logged once, however often it is read.
	if err := store.keepReadings("a", Readings{Groups: map[string]GroupQuota{}, Unknown: []string{"Orchestrator (Neon)"}}, QuotaFromJob, time.Now()); err != nil {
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
	view, _ := json.Marshal(View(cfg, st, nil, time.Now()))
	for _, file := range []string{"state.json", "events.jsonl", "pool.json"} {
		data, _ := os.ReadFile(filepath.Join(store.Root, file))
		view = append(view, data...)
	}
	for _, secret := range []string{secretName, secretEmail, "Pro", "example.com/p.png"} {
		if strings.Contains(string(view), secret) {
			t.Fatalf("%q reached the pool's files or view", secret)
		}
	}
}

func TestAJobsAgyIsReadAsTheAttemptEnds(t *testing.T) {
	store := poolWith(t)
	var reads atomic.Int32
	seam(t, &readAgyQuota, func(context.Context, int) (Readings, error) {
		reads.Add(1)
		return Readings{Groups: map[string]GroupQuota{gemini.QuotaGroupNonGoogle: {Fraction: 0.5, ResetAt: time.Now().Add(time.Hour)}}}, nil
	})
	port := JobPort{Store: store}
	port.WatchQuota(context.Background(), "a", 1)(false)
	if reads.Load() != 0 {
		t.Fatal("a cancelled attempt was read")
	}
	done := port.WatchQuota(context.Background(), "a", 1)
	done(true)
	done(true)
	if !QuotaReadable() {
		return
	}
	if reads.Load() != 1 {
		t.Fatalf("read %d times as the attempt ended", reads.Load())
	}
	_, st, _ := store.Load()
	if q := st.Accounts["a"].Groups[gemini.QuotaGroupNonGoogle].Quota; q == nil || q.Source != QuotaFromJob {
		t.Fatalf("reading %+v", q)
	}
}
