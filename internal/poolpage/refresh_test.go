package poolpage

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/nklisch/peeragent/internal/accountpool"
	"github.com/nklisch/peeragent/internal/agypool"
	"github.com/nklisch/peeragent/internal/claudepool"
	"github.com/nklisch/peeragent/internal/codexpool"
	"github.com/nklisch/peeragent/internal/gemini"
	"github.com/nklisch/peeragent/internal/jobs"
	"github.com/nklisch/peeragent/internal/testsupport/fakeagy"
	"github.com/nklisch/peeragent/internal/testsupport/fakecodex"
)

func decodeField(t *testing.T, body, field string) string {
	t.Helper()
	var m map[string]string
	if err := json.Unmarshal([]byte(body), &m); err != nil {
		t.Fatalf("decode %q: %v", body, err)
	}
	return m[field]
}

func TestRefreshClaudeHandler(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PEERAGENT_STATE_DIR", filepath.Join(dir, "jobs"))
	t.Setenv("PEERAGENT_CLAUDE_POOL_DIR", filepath.Join(dir, "claude-pool"))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	modeFile := filepath.Join(dir, "mode")
	const freshReply = `{"type":"control_response","response":{"request_id":"meter","subtype":"success","response":{"rate_limits_available":true,"rate_limits":{"five_hour":{"utilization":25,"resets_at":"2099-01-01T05:00:00Z"},"seven_day":{"utilization":40,"resets_at":"2099-01-07T00:00:00Z"}}}}}`
	const waitReply = `{"type":"control_response","response":{"request_id":"meter","subtype":"error","error":"HTTP 429 rate limit exceeded, please try again later"}}`
	script := fmt.Sprintf(`#!/bin/sh
set -eu
read -r line
case "$line" in *get_usage*skip_behaviors*) ;; *) exit 2;; esac
mode=""
if [ -f %q ]; then mode=$(cat %q); fi
case "$mode" in
  wait) echo '%s';;
  *) echo '%s';;
esac
`, modeFile, modeFile, waitReply, freshReply)
	if err := os.WriteFile(filepath.Join(bin, "claude"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	store, err := claudepool.Open()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Add(-time.Second)
	if err := store.Update(now, func(cfg *accountpool.Config, st *accountpool.State) ([]accountpool.Event, error) {
		cfg.Accounts = []accountpool.Account{
			{Name: "blue", Enabled: true, Automatic: true},
			{Name: "lapsed", Enabled: true, Automatic: true},
			{Name: "cooling", Enabled: true, Automatic: true},
		}
		st.Accounts = map[string]accountpool.AccountState{
			"blue":    {QuotaProbedAt: now},
			"lapsed":  {NeedsSignIn: now},
			"cooling": {CooldownUntil: now.Add(15 * time.Minute), CooldownReason: "provider"},
		}
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"blue", "lapsed", "cooling"} {
		if err := os.MkdirAll(store.ManagedAccountDir(name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	// Seed a fresh reading 1s ago to prove refresh skips the 5-minute idle interval.
	if err := store.KeepReadings("blue", accountpool.Readings{
		Groups: map[string]accountpool.GroupQuota{
			"claude": {Windows: []accountpool.Window{{ID: "5h", Window: "5h", Fraction: 0.90, ResetAt: now.Add(time.Hour)}}},
		},
	}, accountpool.QuotaFromProbe, now); err != nil {
		t.Fatal(err)
	}

	srv, err := New(Options{Store: agypool.Store{Root: filepath.Join(dir, "agy")}, ClaudeStore: &store}, testPort)
	if err != nil {
		t.Fatal(err)
	}

	// Refreshes immediately right after a reading and updates usage.
	code, body := srv.testDo(t, "POST", "/api/claude/accounts/blue/refresh", "{}")
	if code != http.StatusOK || decodeField(t, body, "message") != "Usage refreshed" {
		t.Fatalf("refresh blue: %d %s", code, body)
	}
	v, err := store.Snapshot(time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	q := v.Accounts[0].Groups[0].Quota
	if q == nil || !q.ReadAt.After(now) || len(q.Windows) != 2 || q.Windows[0].Fraction != 0.75 {
		t.Fatalf("expected updated reading, got %+v", q)
	}

	// Already running read replies with the reason.
	done, ok := srv.claudeProbes.begin("blue")
	if !ok {
		t.Fatal("begin failed")
	}
	code, body = srv.testDo(t, "POST", "/api/claude/accounts/blue/refresh", "{}")
	done()
	if code != http.StatusConflict || !strings.Contains(decodeField(t, body, "error"), "already running") {
		t.Fatalf("in-flight refresh: %d %s", code, body)
	}

	// Lapsed sign-in replies with the reason.
	code, body = srv.testDo(t, "POST", "/api/claude/accounts/lapsed/refresh", "{}")
	if code != http.StatusConflict || !strings.Contains(decodeField(t, body, "error"), "sign-in") {
		t.Fatalf("lapsed refresh: %d %s", code, body)
	}

	// Provider cooldown replies with the reason.
	code, body = srv.testDo(t, "POST", "/api/claude/accounts/cooling/refresh", "{}")
	if code != http.StatusConflict || !strings.Contains(decodeField(t, body, "error"), "cooling") {
		t.Fatalf("cooling refresh: %d %s", code, body)
	}

	// Live provider request to wait replies with the reason.
	if err := os.WriteFile(modeFile, []byte("wait"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, body = srv.testDo(t, "POST", "/api/claude/accounts/blue/refresh", "{}")
	if code != http.StatusConflict || !strings.Contains(decodeField(t, body, "error"), "wait") {
		t.Fatalf("rate-limited refresh: %d %s", code, body)
	}
}

func TestRefreshCodexHandler(t *testing.T) {
	fakecodex.Install(t)
	t.Setenv("PEERAGENT_STATE_DIR", t.TempDir())
	s := codexpool.Store{Root: t.TempDir()}
	if _, err := s.Add(t.Context(), codexpool.SignInIO{}, codexpool.AddOptions{Name: "blue"}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if err := s.Update(now, func(cfg *codexpool.Config, st *codexpool.State) ([]codexpool.Event, error) {
		cfg.Accounts = append(cfg.Accounts,
			codexpool.Account{Name: "lapsed", Enabled: true, Automatic: true},
			codexpool.Account{Name: "cooling", Enabled: true, Automatic: true},
		)
		*st = st.Clone()
		lapsed := st.Account("lapsed")
		lapsed.NeedsSignIn = now
		st.Accounts["lapsed"] = lapsed
		cooling := st.Account("cooling")
		cooling.CooldownUntil = now.Add(10 * time.Minute)
		cooling.CooldownReason = "retry in 10m"
		st.Accounts["cooling"] = cooling
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}
	// Mark a planned reset credit and mark blue spent to prove Refresh records
	// readings only and never claims a reset credit.
	if err := s.PlanReset("blue", "rc_1", true); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.AccountDir("blue"), "fake-spent"), []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}

	srv, err := New(Options{Store: agypool.Store{Root: t.TempDir()}, CodexStore: &s}, testPort)
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.refresh(); err != nil {
		t.Fatal(err)
	}
	before := srv.cached.Load().Codex.Accounts[0].Groups[0].Quota.ReadAt

	// Reads right after Add's reading, updates state to spent, and never claims rc_1.
	code, body := srv.testDo(t, "POST", "/api/codex/accounts/blue/refresh", "{}")
	if code != http.StatusOK || decodeField(t, body, "message") != "Usage refreshed" {
		t.Fatalf("refresh blue: %d %s", code, body)
	}
	after := srv.cached.Load().Codex.Accounts[0]
	if after.Groups[0].State != "spent" || !after.Groups[0].Quota.ReadAt.After(before) {
		t.Fatalf("expected fresh spent reading after %v, got %+v", before, after.Groups[0])
	}
	if _, err := os.Stat(filepath.Join(s.AccountDir("blue"), "fake-reset-consumed")); !os.IsNotExist(err) {
		t.Fatal("refresh must not claim a planned reset credit")
	}

	// Already running read replies with the reason.
	done, ok := srv.codexProbes.begin("blue")
	if !ok {
		t.Fatal("begin failed")
	}
	code, body = srv.testDo(t, "POST", "/api/codex/accounts/blue/refresh", "{}")
	done()
	if code != http.StatusConflict || !strings.Contains(decodeField(t, body, "error"), "already running") {
		t.Fatalf("in-flight refresh: %d %s", code, body)
	}

	// Lapsed sign-in replies with the reason.
	code, body = srv.testDo(t, "POST", "/api/codex/accounts/lapsed/refresh", "{}")
	if code != http.StatusConflict || !strings.Contains(decodeField(t, body, "error"), "sign-in") {
		t.Fatalf("lapsed refresh: %d %s", code, body)
	}

	// Provider cooldown replies with the reason.
	code, body = srv.testDo(t, "POST", "/api/codex/accounts/cooling/refresh", "{}")
	if code != http.StatusConflict || !strings.Contains(decodeField(t, body, "error"), "cooling") {
		t.Fatalf("cooling refresh: %d %s", code, body)
	}
}

func TestRefreshAntigravityHandler(t *testing.T) {
	now := time.Now().UTC()
	summary := fmt.Sprintf(`{"response":{"groups":[
		{"displayName":"Gemini 4","buckets":[
			{"bucketId":"gw","window":"weekly","remainingFraction":0.85,"resetTime":%q},
			{"bucketId":"g5","window":"5h","remainingFraction":0.72,"resetTime":%q}
		]},
		{"displayName":"Claude Opus","buckets":[
			{"bucketId":"cw","window":"weekly","remainingFraction":0.60,"resetTime":%q},
			{"bucketId":"c5","window":"5h","remainingFraction":0.50,"resetTime":%q}
		]}
	]}}`,
		now.Add(5*24*time.Hour).Format(time.RFC3339),
		now.Add(4*time.Hour).Format(time.RFC3339),
		now.Add(6*24*time.Hour).Format(time.RFC3339),
		now.Add(3*time.Hour).Format(time.RFC3339),
	)
	p := newPage(t, fakeagy.Script{QuotaSummary: summary}, "a", "lapsed", "cooling", "busy")

	// Seed a fresh reading on "a" right now to prove refresh skips the idle interval.
	priorAt := now.Add(-time.Second)
	if err := p.store.Update(now, func(_ *agypool.Config, st *agypool.State) ([]agypool.Event, error) {
		*st = agypool.ApplyQuota(*st, "a", agypool.Readings{
			Groups: map[string]agypool.GroupQuota{
				gemini.QuotaGroupGemini:    {Windows: []agypool.Window{{ID: "gw", Window: "weekly", Fraction: 0.40, ResetAt: now.Add(time.Hour)}}},
				gemini.QuotaGroupNonGoogle: {Windows: []agypool.Window{{ID: "cw", Window: "weekly", Fraction: 0.40, ResetAt: now.Add(time.Hour)}}},
			},
			At: priorAt,
		}, agypool.QuotaFromProbe, priorAt)
		*st = st.Clone()
		a := st.Account("a")
		a.QuotaProbedAt = priorAt
		st.Accounts["a"] = a
		lapsed := st.Account("lapsed")
		lapsed.NeedsSignIn = priorAt
		st.Accounts["lapsed"] = lapsed
		cooling := st.Account("cooling")
		cooling.CooldownUntil = now.Add(20 * time.Minute)
		cooling.CooldownReason = "retry in 20m"
		st.Accounts["cooling"] = cooling
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}

	// Unreadable host replies with the reason (tested on every OS via Spec seam).
	origReadable := agypool.Spec.QuotaReadable
	agypool.Spec.QuotaReadable = func() bool { return false }
	code, body := p.do("POST", "/api/accounts/a/refresh", "{}", true)
	agypool.Spec.QuotaReadable = origReadable
	if code != http.StatusConflict || !strings.Contains(strings.ToLower(decodeField(t, body, "error")), "quota") && !strings.Contains(strings.ToLower(decodeField(t, body, "error")), "usage") {
		t.Fatalf("unreadable refresh: %d %s", code, body)
	}

	if !agypool.QuotaReadable() {
		return
	}

	// Refreshes right after a reading, updates both groups, and sends no prompt.
	out := p.post("/api/accounts/a/refresh", "{}")
	if decodeField(t, out, "message") != "Usage refreshed" {
		t.Fatalf("refresh a: %s", out)
	}
	_, st := p.files()
	gq := st.Accounts["a"].Groups[gemini.QuotaGroupGemini].Quota
	nq := st.Accounts["a"].Groups[gemini.QuotaGroupNonGoogle].Quota
	if gq == nil || !gq.ReadAt.After(priorAt) || gq.Windows[0].Fraction != 0.85 || nq == nil || nq.Windows[0].Fraction != 0.60 {
		t.Fatalf("expected refreshed readings, got gemini=%+v non-google=%+v", gq, nq)
	}
	for _, entry := range fakeagy.Read(t, p.record) {
		if entry.Method == "session/prompt" {
			t.Fatal("refresh sent a prompt that spends quota")
		}
	}

	// Already running read replies with the reason.
	done, ok := p.server.probes.begin("a")
	if !ok {
		t.Fatal("begin failed")
	}
	code, body = p.do("POST", "/api/accounts/a/refresh", "{}", true)
	done()
	if code != http.StatusConflict || !strings.Contains(decodeField(t, body, "error"), "already running") {
		t.Fatalf("in-flight refresh: %d %s", code, body)
	}

	// Lapsed sign-in replies with the reason.
	code, body = p.do("POST", "/api/accounts/lapsed/refresh", "{}", true)
	if code != http.StatusConflict || !strings.Contains(decodeField(t, body, "error"), "sign-in") {
		t.Fatalf("lapsed refresh: %d %s", code, body)
	}

	// Provider cooldown replies with the reason.
	code, body = p.do("POST", "/api/accounts/cooling/refresh", "{}", true)
	if code != http.StatusConflict || !strings.Contains(decodeField(t, body, "error"), "cooling") {
		t.Fatalf("cooling refresh: %d %s", code, body)
	}

	// Running job on the account replies that the running job keeps the reading fresh.
	worker := jobs.IdentifyProcess(os.Getpid())
	if _, err := jobs.WriteIndexedJob(jobs.IndexedJob{
		ID:        "20261213T090000Z-12345678",
		Agent:     "gemini",
		Model:     "gemini-4-neon",
		Account:   "busy",
		CWD:       t.TempDir(),
		Status:    jobs.StatusRunning,
		StartedAt: now,
		Worker:    &worker,
	}); err != nil {
		t.Fatal(err)
	}
	code, body = p.do("POST", "/api/accounts/busy/refresh", "{}", true)
	if code != http.StatusConflict || !strings.Contains(decodeField(t, body, "error"), "running") {
		t.Fatalf("running-job refresh: %d %s", code, body)
	}
}
