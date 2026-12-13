package poolpage

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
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

func waitFile(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", path)
}

func countLines(t *testing.T, path string) int {
	t.Helper()
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if line != "" {
			n++
		}
	}
	return n
}

func countAgyStarts(t *testing.T, record string) int {
	t.Helper()
	if _, err := os.Stat(record); os.IsNotExist(err) {
		return 0
	}
	n := 0
	for _, e := range fakeagy.Read(t, record) {
		if e.PID != 0 {
			n++
		}
	}
	return n
}

func doWithContext(ctx context.Context, srv *Server, method, path, body string, csrf bool) (int, string) {
	req := httptest.NewRequest(method, "http://127.0.0.1:4319"+path, strings.NewReader(body)).WithContext(ctx)
	if csrf {
		req.Header.Set(csrfHeader, srv.csrf)
	}
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	return w.Code, w.Body.String()
}

var initialTemplateRe = regexp.MustCompile(`<template id="initial">([^<]*)</template>`)

func parseInitialPool(t *testing.T, html string) PoolView {
	t.Helper()
	m := initialTemplateRe.FindStringSubmatch(html)
	if m == nil {
		t.Fatalf("missing initial template in page HTML")
	}
	var v PoolView
	if err := json.Unmarshal([]byte(m[1]), &v); err != nil {
		t.Fatalf("unmarshal initial pool JSON: %v", err)
	}
	return v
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
	gateFile := filepath.Join(dir, "gate")
	enteredFile := filepath.Join(dir, "entered")
	callsFile := filepath.Join(dir, "calls")
	const freshReply = `{"type":"control_response","response":{"request_id":"meter","subtype":"success","response":{"rate_limits_available":true,"rate_limits":{"five_hour":{"utilization":25,"resets_at":"2099-01-01T05:00:00Z"},"seven_day":{"utilization":40,"resets_at":"2099-01-07T00:00:00Z"}}}}}`
	const waitReply = `{"type":"control_response","response":{"request_id":"meter","subtype":"error","error":"HTTP 429 rate limit exceeded, please try again in 90 seconds"}}`
	const failReply = `{"type":"control_response","response":{"request_id":"meter","subtype":"error","error":"internal error"}}`
	script := fmt.Sprintf(`#!/bin/sh
set -eu
echo 1 >> %q
read -r line
case "$line" in *get_usage*skip_behaviors*) ;; *) exit 2;; esac
if [ -f %q ]; then
  echo 1 > %q
  while [ -f %q ]; do sleep 0.02; done
fi
mode=""
if [ -f %q ]; then mode=$(cat %q); fi
case "$mode" in
  wait) echo '%s';;
  fail) echo '%s';;
  *) echo '%s';;
esac
`, callsFile, gateFile, enteredFile, gateFile, modeFile, modeFile, waitReply, failReply, freshReply)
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
	if err := os.WriteFile(filepath.Join(store.ManagedAccountDir("blue"), ".credentials.json"),
		[]byte(`{"claudeAiOauth":{"accessToken":"tok","refreshToken":"ref","expiresAt":4102444800000}}`), 0o600); err != nil {
		t.Fatal(err)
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
	t.Cleanup(srv.claudeProbes.stop)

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

	// Finding 18: Real competing reader in both orders with provider call counting.
	// Order 1: Manual Refresh held open -> GET /api/pool (idle due) + second POST /refresh.
	if err := store.Update(time.Now().UTC(), func(_ *accountpool.Config, st *accountpool.State) ([]accountpool.Event, error) {
		*st = st.Clone()
		a := st.Account("blue")
		a.QuotaProbedAt = time.Now().UTC().Add(-10 * time.Minute)
		st.Accounts["blue"] = a
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}
	beforeCalls := countLines(t, callsFile)
	if err := os.WriteFile(gateFile, []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
	manualDone := make(chan int, 1)
	go func() {
		c, _ := doWithContext(t.Context(), srv, "POST", "/api/claude/accounts/blue/refresh", "{}", true)
		manualDone <- c
	}()
	waitFile(t, enteredFile)

	// Persisted reservation must be active while blocked.
	_, st, _ := store.Load()
	if st.Account("blue").Probing(time.Now().UTC()).IsZero() {
		t.Fatal("expected persisted reservation during Claude refresh")
	}
	// Pool poll while manual refresh is open must NOT start an idle reader and must report refreshing.
	code, poolBody := srv.testDo(t, "GET", "/api/pool", "")
	if code != http.StatusOK {
		t.Fatalf("GET /api/pool: %d %s", code, poolBody)
	}
	var pv PoolView
	if err := json.Unmarshal([]byte(poolBody), &pv); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(pv.Refreshing, "claude/blue") {
		t.Fatalf("expected claude/blue in refreshing, got %v", pv.Refreshing)
	}
	// Second manual refresh gets 409 already running.
	code, body = srv.testDo(t, "POST", "/api/claude/accounts/blue/refresh", "{}")
	if code != http.StatusConflict || !strings.Contains(decodeField(t, body, "error"), "already running") {
		t.Fatalf("in-flight refresh: %d %s", code, body)
	}
	// Release with failure and confirm cleanup lets next Refresh enter.
	if err := os.WriteFile(modeFile, []byte("fail"), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(gateFile)
	if c := <-manualDone; c != http.StatusConflict {
		t.Fatalf("expected failed refresh 409, got %d", c)
	}
	_ = os.Remove(enteredFile)
	_ = os.Remove(modeFile)
	if got := countLines(t, callsFile) - beforeCalls; got != 1 {
		t.Fatalf("expected 1 provider call in order 1, got %d", got)
	}
	_, st, _ = store.Load()
	if !st.Account("blue").Probing(time.Now().UTC()).IsZero() {
		t.Fatal("reservation not cleared after failed Claude refresh")
	}

	// Order 2: Idle reader started by GET /api/pool held open -> POST /refresh gets 409.
	if err := store.Update(time.Now().UTC(), func(_ *accountpool.Config, st *accountpool.State) ([]accountpool.Event, error) {
		*st = st.Clone()
		a := st.Account("blue")
		a.QuotaProbedAt = time.Now().UTC().Add(-10 * time.Minute)
		st.Accounts["blue"] = a
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}
	beforeCalls = countLines(t, callsFile)
	if err := os.WriteFile(gateFile, []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, _ = srv.testDo(t, "GET", "/api/pool", "")
	if code != http.StatusOK {
		t.Fatalf("GET /api/pool: %d", code)
	}
	waitFile(t, enteredFile)
	code, body = srv.testDo(t, "POST", "/api/claude/accounts/blue/refresh", "{}")
	if code != http.StatusConflict || !strings.Contains(decodeField(t, body, "error"), "already running") {
		t.Fatalf("refresh during idle probe: %d %s", code, body)
	}
	_ = os.Remove(gateFile)
	srv.claudeProbes.wg.Wait()
	_ = os.Remove(enteredFile)
	if got := countLines(t, callsFile) - beforeCalls; got != 1 {
		t.Fatalf("expected 1 provider call in order 2, got %d", got)
	}

	// Cancellation clears reservation and allows next Refresh to succeed.
	if err := os.WriteFile(gateFile, []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
	cancelCtx, cancel := context.WithCancel(t.Context())
	cancelDone := make(chan struct{})
	go func() {
		defer close(cancelDone)
		_, _ = doWithContext(cancelCtx, srv, "POST", "/api/claude/accounts/blue/refresh", "{}", true)
	}()
	waitFile(t, enteredFile)
	cancel()
	_ = os.Remove(gateFile)
	<-cancelDone
	_ = os.Remove(enteredFile)
	_, st, _ = store.Load()
	if !st.Account("blue").Probing(time.Now().UTC()).IsZero() {
		t.Fatal("reservation not cleared after canceled Claude refresh")
	}
	code, body = srv.testDo(t, "POST", "/api/claude/accounts/blue/refresh", "{}")
	if code != http.StatusOK {
		t.Fatalf("refresh after cancel failed: %d %s", code, body)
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

	// Live provider request to wait replies with the reason and backoff.
	if err := os.WriteFile(modeFile, []byte("wait"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, body = srv.testDo(t, "POST", "/api/claude/accounts/blue/refresh", "{}")
	if code != http.StatusConflict || !strings.Contains(decodeField(t, body, "error"), "wait") {
		t.Fatalf("rate-limited refresh: %d %s", code, body)
	}
}

func TestRefreshCodexHandler(t *testing.T) {
	_, record := fakecodex.Install(t)
	// Finding 17: Fixed synthetic identity before Add so Refresh keeps the plan intact.
	t.Setenv("FAKE_CODEX_EMAIL", "blue@example.invalid")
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
		// Make cooling's reading old so it would be due if cooldown were ignored (Finding 8).
		cooling.QuotaProbedAt = now.Add(-10 * time.Minute)
		st.Accounts["cooling"] = cooling
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.Prepare("cooling"); err != nil {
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

	srv, err := New(Options{
		Store:      agypool.Store{Root: t.TempDir()},
		CodexStore: &s,
		CodexProbe: s.ProbeQuota,
	}, testPort)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.codexProbes.stop)
	if err := srv.refresh(); err != nil {
		t.Fatal(err)
	}
	before := srv.cached.Load().Codex.Accounts[0].Groups[0].Quota.ReadAt

	// Reads right after Add's reading, updates state to spent, and keeps rc_1 planned and unconsumed.
	code, body := srv.testDo(t, "POST", "/api/codex/accounts/blue/refresh", "{}")
	if code != http.StatusOK || decodeField(t, body, "message") != "Usage refreshed" {
		t.Fatalf("refresh blue: %d %s", code, body)
	}
	after := srv.cached.Load().Codex.Accounts[0]
	if after.Groups[0].State != "spent" || !after.Groups[0].Quota.ReadAt.After(before) {
		t.Fatalf("expected fresh spent reading after %v, got %+v", before, after.Groups[0])
	}
	if !after.PlannedResets["rc_1"] {
		t.Fatal("planned reset rc_1 was cleared instead of kept planned")
	}
	if len(after.ScheduledResets) != 0 {
		t.Fatalf("unexpected scheduled resets added: %v", after.ScheduledResets)
	}
	if _, err := os.Stat(filepath.Join(s.AccountDir("blue"), "fake-reset-consumed")); !os.IsNotExist(err) {
		t.Fatal("refresh must not claim a planned reset credit")
	}

	// Finding 8: Cooldown refusal followed immediately by GET /api/pool must make 0 provider calls.
	beforeCalls := countLines(t, record)
	code, body = srv.testDo(t, "POST", "/api/codex/accounts/cooling/refresh", "{}")
	if code != http.StatusConflict || !strings.Contains(decodeField(t, body, "error"), "cooling") {
		t.Fatalf("cooling refresh: %d %s", code, body)
	}
	// Make blue's reading very fresh so only cooling could be due during GET /api/pool.
	if err := srv.refresh(); err != nil {
		t.Fatal(err)
	}
	code, _ = srv.testDo(t, "GET", "/api/pool", "")
	if code != http.StatusOK {
		t.Fatalf("follow-up pool poll: %d", code)
	}
	srv.codexProbes.wg.Wait()
	if got := countLines(t, record) - beforeCalls; got != 0 {
		t.Fatalf("follow-up poll after cooldown refusal made %d provider calls, want 0", got)
	}

	// Expire cooling's cooldown -> follow-up poll resumes the due idle read.
	if err := s.Update(time.Now().UTC(), func(_ *codexpool.Config, st *codexpool.State) ([]codexpool.Event, error) {
		*st = st.Clone()
		c := st.Account("cooling")
		c.CooldownUntil = time.Now().UTC().Add(-time.Second)
		st.Accounts["cooling"] = c
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := srv.refresh(); err != nil {
		t.Fatal(err)
	}
	code, _ = srv.testDo(t, "GET", "/api/pool", "")
	if code != http.StatusOK {
		t.Fatalf("post-cooldown pool poll: %d", code)
	}
	srv.codexProbes.wg.Wait()
	if got := countLines(t, record) - beforeCalls; got != 1 {
		t.Fatalf("expected 1 provider call after cooldown expired, got %d", got)
	}

	// Finding 17 (part 2): Make blue's idle read due and verify exactly one automatic claim.
	old := time.Now().UTC().Add(-2 * time.Minute)
	if err := s.Update(time.Now().UTC(), func(_ *codexpool.Config, st *codexpool.State) ([]codexpool.Event, error) {
		*st = st.Clone()
		b := st.Account("blue")
		b.QuotaProbedAt = old
		g := b.Groups[codexpool.QuotaGroupCodex]
		g.NewestRead = old
		b.Groups[codexpool.QuotaGroupCodex] = g
		st.Accounts["blue"] = b
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}
	probed, err := s.ProbeQuota(t.Context(), "blue")
	if err != nil || !probed {
		t.Fatalf("due idle ProbeQuota: probed=%v err=%v", probed, err)
	}
	if _, err := os.Stat(filepath.Join(s.AccountDir("blue"), "fake-reset-consumed")); err != nil {
		t.Fatalf("expected due idle read to claim planned reset credit once: %v", err)
	}
	status, err := s.Snapshot(time.Now().UTC())
	if err != nil || len(status.ResetEvents) != 1 {
		t.Fatalf("expected 1 automatic reset claim event, got %+v err=%v", status.ResetEvents, err)
	}

	// Finding 18: Real competing idle reader in both orders with provider call counting.
	gate := filepath.Join(s.AccountDir("blue"), "fake-gate")
	entered := filepath.Join(s.AccountDir("blue"), "fake-gate-entered")

	// Order 1: Manual Refresh held open -> GET /api/pool + second POST /refresh -> 1 provider start.
	old = time.Now().UTC().Add(-2 * time.Minute)
	if err := s.Update(time.Now().UTC(), func(_ *codexpool.Config, st *codexpool.State) ([]codexpool.Event, error) {
		*st = st.Clone()
		b := st.Account("blue")
		b.QuotaProbedAt = old
		g := b.Groups[codexpool.QuotaGroupCodex]
		g.NewestRead = old
		if g.Quota != nil {
			g.Quota.ReadAt = old
		}
		b.Groups[codexpool.QuotaGroupCodex] = g
		st.Accounts["blue"] = b
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}
	_ = srv.refresh()
	beforeCalls = countLines(t, record)
	if err := os.WriteFile(gate, []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
	manualDone := make(chan int, 1)
	go func() {
		c, _ := doWithContext(t.Context(), srv, "POST", "/api/codex/accounts/blue/refresh", "{}", true)
		manualDone <- c
	}()
	waitFile(t, entered)
	_, st, _ := s.Load()
	if st.Account("blue").Probing(time.Now().UTC()).IsZero() {
		t.Fatal("expected persisted reservation during Codex refresh")
	}
	code, _ = srv.testDo(t, "GET", "/api/pool", "")
	if code != http.StatusOK {
		t.Fatalf("GET /api/pool: %d", code)
	}
	code, body = srv.testDo(t, "POST", "/api/codex/accounts/blue/refresh", "{}")
	if code != http.StatusConflict || !strings.Contains(decodeField(t, body, "error"), "already running") {
		t.Fatalf("in-flight refresh: %d %s", code, body)
	}
	_ = os.Remove(gate)
	if c := <-manualDone; c != http.StatusOK {
		t.Fatalf("manual refresh failed: %d", c)
	}
	_ = os.Remove(entered)
	if got := countLines(t, record) - beforeCalls; got != 1 {
		t.Fatalf("expected 1 codex start in order 1, got %d", got)
	}

	// Order 2: Idle reader from GET /api/pool held open -> POST /refresh gets 409 -> 1 provider start.
	if err := s.Update(time.Now().UTC(), func(_ *codexpool.Config, st *codexpool.State) ([]codexpool.Event, error) {
		*st = st.Clone()
		b := st.Account("blue")
		b.QuotaProbedAt = old
		g := b.Groups[codexpool.QuotaGroupCodex]
		g.NewestRead = old
		if g.Quota != nil {
			g.Quota.ReadAt = old
		}
		b.Groups[codexpool.QuotaGroupCodex] = g
		st.Accounts["blue"] = b
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}
	_ = srv.refresh()
	beforeCalls = countLines(t, record)
	if err := os.WriteFile(gate, []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, _ = srv.testDo(t, "GET", "/api/pool", "")
	if code != http.StatusOK {
		t.Fatalf("GET /api/pool: %d", code)
	}
	waitFile(t, entered)
	code, body = srv.testDo(t, "POST", "/api/codex/accounts/blue/refresh", "{}")
	if code != http.StatusConflict || !strings.Contains(decodeField(t, body, "error"), "already running") {
		t.Fatalf("refresh during idle probe: %d %s", code, body)
	}
	_ = os.Remove(gate)
	srv.codexProbes.wg.Wait()
	_ = os.Remove(entered)
	if got := countLines(t, record) - beforeCalls; got != 1 {
		t.Fatalf("expected 1 codex start in order 2, got %d", got)
	}

	// Lapsed sign-in replies with the reason.
	code, body = srv.testDo(t, "POST", "/api/codex/accounts/lapsed/refresh", "{}")
	if code != http.StatusConflict || !strings.Contains(decodeField(t, body, "error"), "sign-in") {
		t.Fatalf("lapsed refresh: %d %s", code, body)
	}
}

func TestRefreshAntigravityHandler(t *testing.T) {
	now := time.Now().UTC()
	dir := t.TempDir()
	gateFile := filepath.Join(dir, "agy-gate")
	startedFile := filepath.Join(dir, "agy-started")
	failFile := filepath.Join(dir, "agy-fail")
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
	p := newPage(t, fakeagy.Script{
		QuotaSummary:     summary,
		QuotaGateFile:    gateFile,
		QuotaStartedFile: startedFile,
		QuotaFailFile:    failFile,
	}, "a", "lapsed", "cooling", "busy")
	// Wire real idle prober for Findings 8, 16, and 18.
	p.server.probes = newProber(p.store.ProbeQuota)
	t.Cleanup(p.server.probes.stop)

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

	// Running job on "busy" before testing idle polls so busy is not idle-probed.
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

	// Finding 8: Cooldown refusal followed immediately by GET /api/pool makes 0 provider calls;
	// after cooldown expires, GET /api/pool resumes the due idle read.
	if err := p.server.refresh(); err != nil {
		t.Fatal(err)
	}
	beforeStarts := countAgyStarts(t, p.record)
	code, body = p.do("POST", "/api/accounts/cooling/refresh", "{}", true)
	if code != http.StatusConflict || !strings.Contains(decodeField(t, body, "error"), "cooling") {
		t.Fatalf("cooling refresh: %d %s", code, body)
	}
	code, _ = p.do("GET", "/api/pool", "", true)
	if code != http.StatusOK {
		t.Fatalf("follow-up pool poll: %d", code)
	}
	p.server.probes.wg.Wait()
	if got := countAgyStarts(t, p.record) - beforeStarts; got != 0 {
		t.Fatalf("follow-up poll after cooldown refusal started agy %d times, want 0", got)
	}
	// Expire cooldown -> idle read resumes.
	if err := p.store.Update(time.Now().UTC(), func(_ *agypool.Config, st *agypool.State) ([]agypool.Event, error) {
		*st = st.Clone()
		c := st.Account("cooling")
		c.CooldownUntil = time.Now().UTC().Add(-time.Second)
		st.Accounts["cooling"] = c
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}
	_ = p.server.refresh()
	code, _ = p.do("GET", "/api/pool", "", true)
	if code != http.StatusOK {
		t.Fatalf("post-cooldown pool poll: %d", code)
	}
	p.server.probes.wg.Wait()
	if got := countAgyStarts(t, p.record) - beforeStarts; got != 1 {
		t.Fatalf("expected 1 agy start after cooldown expired, got %d", got)
	}

	// Findings 16 & 18: Real competing reader in both orders + two tabs & reload visibility.
	// Make "a" lack a fresh reading so GET /api/pool would want to idle-probe it.
	staleAt := time.Now().UTC().Add(-20 * time.Minute)
	if err := p.store.Update(time.Now().UTC(), func(_ *agypool.Config, st *agypool.State) ([]agypool.Event, error) {
		*st = st.Clone()
		a := st.Account("a")
		a.QuotaProbedAt = staleAt
		for k, g := range a.Groups {
			g.Quota = nil
			a.Groups[k] = g
		}
		st.Accounts["a"] = a
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}
	_ = p.server.refresh()

	// Order 1: Manual Refresh held open -> GET /api/pool (Tab 2) + GET / (reload) show refreshing;
	// idle probe does NOT start; second POST /refresh gets 409.
	beforeStarts = countAgyStarts(t, p.record)
	if err := os.WriteFile(gateFile, []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
	manualDone := make(chan int, 1)
	go func() {
		c, _ := doWithContext(t.Context(), p.server, "POST", "/api/accounts/a/refresh", "{}", true)
		manualDone <- c
	}()
	waitFile(t, startedFile)

	_, st = p.files()
	if st.Accounts["a"].Probing(time.Now().UTC()).IsZero() {
		t.Fatal("expected persisted reservation during Antigravity refresh")
	}
	// Tab 2 poll reports "agy/a" in refreshing.
	code, poolBody := p.do("GET", "/api/pool", "", true)
	if code != http.StatusOK {
		t.Fatalf("GET /api/pool: %d %s", code, poolBody)
	}
	var pv PoolView
	if err := json.Unmarshal([]byte(poolBody), &pv); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(pv.Refreshing, "agy/a") {
		t.Fatalf("expected agy/a in /api/pool refreshing, got %v", pv.Refreshing)
	}
	// Fresh tab / reload HTML initial payload ALSO reports "agy/a" in refreshing.
	code, htmlBody := p.do("GET", "/", "", false)
	if code != http.StatusOK {
		t.Fatalf("GET /: %d", code)
	}
	if initView := parseInitialPool(t, htmlBody); !slices.Contains(initView.Refreshing, "agy/a") {
		t.Fatalf("expected agy/a in initial page data refreshing, got %v", initView.Refreshing)
	}
	// Second manual refresh gets 409 already running.
	code, body = p.do("POST", "/api/accounts/a/refresh", "{}", true)
	if code != http.StatusConflict || !strings.Contains(decodeField(t, body, "error"), "already running") {
		t.Fatalf("in-flight refresh: %d %s", code, body)
	}
	// Release with success and confirm refreshing clears from both /api/pool and GET /.
	_ = os.Remove(gateFile)
	if c := <-manualDone; c != http.StatusOK {
		t.Fatalf("manual refresh failed: %d", c)
	}
	_ = os.Remove(startedFile)
	if got := countAgyStarts(t, p.record) - beforeStarts; got != 1 {
		t.Fatalf("expected 1 agy start in order 1, got %d", got)
	}
	_, poolBody = p.do("GET", "/api/pool", "", true)
	pv = PoolView{}
	_ = json.Unmarshal([]byte(poolBody), &pv)
	if slices.Contains(pv.Refreshing, "agy/a") {
		t.Fatalf("expected agy/a cleared after completion, got %v", pv.Refreshing)
	}

	// Order 2: Idle probe from GET /api/pool held open -> POST /refresh gets 409 -> 1 start.
	if err := p.store.Update(time.Now().UTC(), func(_ *agypool.Config, st *agypool.State) ([]agypool.Event, error) {
		*st = st.Clone()
		a := st.Account("a")
		a.QuotaProbedAt = staleAt
		for k, g := range a.Groups {
			g.Quota = nil
			a.Groups[k] = g
		}
		st.Accounts["a"] = a
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}
	_ = p.server.refresh()
	beforeStarts = countAgyStarts(t, p.record)
	if err := os.WriteFile(gateFile, []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, _ = p.do("GET", "/api/pool", "", true)
	if code != http.StatusOK {
		t.Fatalf("GET /api/pool: %d", code)
	}
	waitFile(t, startedFile)
	code, body = p.do("POST", "/api/accounts/a/refresh", "{}", true)
	if code != http.StatusConflict || !strings.Contains(decodeField(t, body, "error"), "already running") {
		t.Fatalf("refresh during idle probe: %d %s", code, body)
	}
	_ = os.Remove(gateFile)
	p.server.probes.wg.Wait()
	_ = os.Remove(startedFile)
	if got := countAgyStarts(t, p.record) - beforeStarts; got != 1 {
		t.Fatalf("expected 1 agy start in order 2, got %d", got)
	}

	// Cancel a blocked manual refresh -> clears refreshing and reservation so next Refresh enters.
	if err := os.WriteFile(gateFile, []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
	cancelCtx, cancel := context.WithCancel(t.Context())
	cancelDone := make(chan struct{})
	go func() {
		defer close(cancelDone)
		_, _ = doWithContext(cancelCtx, p.server, "POST", "/api/accounts/a/refresh", "{}", true)
	}()
	waitFile(t, startedFile)
	cancel()
	_ = os.Remove(gateFile)
	<-cancelDone
	_ = os.Remove(startedFile)
	_, st = p.files()
	if !st.Accounts["a"].Probing(time.Now().UTC()).IsZero() {
		t.Fatal("reservation not cleared after canceled Antigravity refresh")
	}
	_, htmlBody = p.do("GET", "/", "", false)
	if initView := parseInitialPool(t, htmlBody); slices.Contains(initView.Refreshing, "agy/a") {
		t.Fatalf("expected agy/a cleared after cancel, got %v", initView.Refreshing)
	}
	out = p.post("/api/accounts/a/refresh", "{}")
	if decodeField(t, out, "message") != "Usage refreshed" {
		t.Fatalf("refresh after cancel: %s", out)
	}

	// Lapsed sign-in replies with the reason.
	code, body = p.do("POST", "/api/accounts/lapsed/refresh", "{}", true)
	if code != http.StatusConflict || !strings.Contains(decodeField(t, body, "error"), "sign-in") {
		t.Fatalf("lapsed refresh: %d %s", code, body)
	}
}

// Finding 14: A partial Antigravity reply keeps usable readings, preserves any
// existing older reading on the omitted group, and names both updated and
// unavailable groups.
func TestRefreshAntigravityPartialReply(t *testing.T) {
	if !agypool.QuotaReadable() {
		t.Skip("quota is read on Linux only")
	}
	now := time.Now().UTC()
	geminiOnly := fmt.Sprintf(`{"response":{"groups":[
		{"displayName":"Gemini 4","buckets":[
			{"bucketId":"gw","window":"weekly","remainingFraction":0.91,"resetTime":%q}
		]}
	]}}`, now.Add(5*24*time.Hour).Format(time.RFC3339))
	p := newPage(t, fakeagy.Script{QuotaSummary: geminiOnly}, "a")
	oldAt := now.Add(-5 * time.Minute)
	if err := p.store.Update(now, func(_ *agypool.Config, st *agypool.State) ([]agypool.Event, error) {
		*st = agypool.ApplyQuota(*st, "a", agypool.Readings{
			Groups: map[string]agypool.GroupQuota{
				gemini.QuotaGroupGemini:    {Windows: []agypool.Window{{ID: "gw", Window: "weekly", Fraction: 0.40, ResetAt: now.Add(time.Hour)}}},
				gemini.QuotaGroupNonGoogle: {Windows: []agypool.Window{{ID: "cw", Window: "weekly", Fraction: 0.35, ResetAt: now.Add(time.Hour)}}},
			},
			At: oldAt,
		}, agypool.QuotaFromProbe, oldAt)
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}

	out := p.post("/api/accounts/a/refresh", "{}")
	msg := decodeField(t, out, "message")
	if !strings.Contains(msg, "Gemini") || !strings.Contains(msg, "Opus") || !strings.Contains(strings.ToLower(msg), "unavailable") {
		t.Fatalf("expected partial refresh message naming updated and missing groups, got %q", msg)
	}
	_, st := p.files()
	gq := st.Accounts["a"].Groups[gemini.QuotaGroupGemini].Quota
	nq := st.Accounts["a"].Groups[gemini.QuotaGroupNonGoogle].Quota
	if gq == nil || gq.Windows[0].Fraction != 0.91 || !gq.ReadAt.After(oldAt) {
		t.Fatalf("expected Gemini updated, got %+v", gq)
	}
	if nq == nil || nq.Windows[0].Fraction != 0.35 || !nq.ReadAt.Equal(oldAt) {
		t.Fatalf("expected Opus older reading preserved, got %+v", nq)
	}
}

// Finding 15: Missing agy executable surfaces a specific safe startup error
// through the HTTP handler instead of "agy opened no session".
func TestRefreshAntigravityMissingCLI(t *testing.T) {
	if !agypool.QuotaReadable() {
		t.Skip("quota is read on Linux only")
	}
	p := newPage(t, fakeagy.Script{}, "a")
	t.Setenv("PATH", t.TempDir())
	code, body := p.do("POST", "/api/accounts/a/refresh", "{}", true)
	if code != http.StatusConflict {
		t.Fatalf("expected 409, got %d %s", code, body)
	}
	errText := decodeField(t, body, "error")
	if !strings.Contains(errText, "Antigravity CLI not found in PATH") {
		t.Fatalf("expected missing CLI error, got %q", errText)
	}
}

// Finding 13: readingStamp uses the oldest visible window timestamp (falling
// back to group read_at) and claudeCard reuses it so Claude never shows a newer
// shared age beside older model usage.
func TestReadingStampUsesOldestVisibleWindow(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	src, err := os.ReadFile(filepath.Join("static", "app.js"))
	if err != nil {
		t.Fatal(err)
	}
	script := `
const fs = require('fs');
const code = fs.readFileSync(process.argv[1], 'utf8');
const fnMatch = code.match(/function readingStamp\(account\) \{[\s\S]*?\n\}/);
if (!fnMatch) { console.error("readingStamp not found"); process.exit(2); }
if (!/claudeCard[\s\S]*readingStamp\(account\)/.test(code)) {
  console.error("claudeCard does not reuse readingStamp(account)");
  process.exit(3);
}
function time(iso) { return iso ? Date.parse(iso) : 0; }
eval(fnMatch[0]);

const t1 = "2026-12-13T10:00:00Z";
const t2 = "2026-12-13T10:00:38Z";

// Claude partial update: group read_at and 5h are t2, fable window is t1 -> must return t1.
const claudeGot = readingStamp({
  groups: [{
    group: "claude",
    quota: {
      read_at: t2,
      windows: [
        { window: "5h", read_at: t2, fraction: 0.8 },
        { window: "fable", read_at: t1, fraction: 0.5 },
      ]
    }
  }]
});
if (claudeGot !== Date.parse(t1)) {
  console.error("claude oldest window mismatch:", claudeGot, Date.parse(t1));
  process.exit(4);
}

// Antigravity split sections: each section carries only its group and falls back to group read_at.
const agyGemini = readingStamp({
  groups: [{ group: "gemini", quota: { read_at: t1, windows: [{ window: "weekly", fraction: 0.9 }] } }]
});
const agyOpus = readingStamp({
  groups: [{ group: "non-google", quota: { read_at: t2, windows: [{ window: "weekly", fraction: 0.7 }] } }]
});
if (agyGemini !== Date.parse(t1) || agyOpus !== Date.parse(t2)) {
  console.error("antigravity independent ages mismatch:", agyGemini, agyOpus);
  process.exit(5);
}
`
	cmd := exec.Command(node, "-e", script, filepath.Join("static", "app.js"))
	_ = src
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("node check failed: %v\n%s", err, out)
	}
}
