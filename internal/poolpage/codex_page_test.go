package poolpage

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nklisch/peeragent/internal/accountpool"
	"github.com/nklisch/peeragent/internal/agypool"
	"github.com/nklisch/peeragent/internal/codexpool"
	"github.com/nklisch/peeragent/internal/testsupport/fakecodex"
)

func TestPoolPageShowsCodexAccountsAndThresholdsAndManualReset(t *testing.T) {
	root := t.TempDir()
	agyStore := agypool.Store{Root: filepath.Join(root, "agy-pool")}
	codexStore := codexpool.Store{Root: filepath.Join(root, "codex-pool")}
	now := time.Now().UTC()

	if err := agyStore.Update(now, func(cfg *agypool.Config, _ *agypool.State) ([]agypool.Event, error) {
		cfg.Accounts = []agypool.Account{{Name: "agy-one", Email: "sky@example.org", Priority: 0, Enabled: true, Automatic: true}}
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := codexStore.Update(now, func(cfg *codexpool.Config, st *codexpool.State) ([]codexpool.Event, error) {
		cfg.Accounts = []codexpool.Account{
			{Name: "default", Priority: 0, Enabled: true, Automatic: true, Email: "secret@example.com"},
			{Name: "work", Priority: 1, Enabled: true, Automatic: true},
		}
		*st = codexpool.ApplyQuota(*st, "default", codexpool.Readings{
			Groups: map[string]codexpool.GroupQuota{
				codexpool.QuotaGroupCodex: {Windows: []codexpool.Window{
					{ID: "codex-weekly", Window: "weekly", Fraction: 0.75, ResetAt: now.Add(4 * 24 * time.Hour)},
					{ID: "codex-5h", Window: "5h", Fraction: 0.60, ResetAt: now.Add(3 * time.Hour)},
				}},
			},
			ResetOptions: &codexpool.ResetOptions{
				AvailableResets: 1,
				PlanType:        "pro",
				ResetCredits:    []codexpool.ResetCredit{{ID: "rc-1", Title: "Full reset", ExpiresAt: now.Add(24 * time.Hour)}},
			},
			At: now,
		}, codexpool.QuotaFromProbe, now)
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}

	srv, err := New(Options{Store: agyStore, CodexStore: &codexStore}, testPort)
	if err != nil {
		t.Fatal(err)
	}
	do := func(method, path, body string, csrf bool) (int, string) {
		t.Helper()
		req := httptest.NewRequest(method, "http://127.0.0.1:4319"+path, strings.NewReader(body))
		if csrf {
			req.Header.Set(csrfHeader, srv.csrf)
		}
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, req)
		return w.Code, w.Body.String()
	}

	// GET /api/pool returns both Antigravity and Codex, and never leaks email.
	code, body := do("GET", "/api/pool", "", false)
	if code != http.StatusOK {
		t.Fatalf("GET /api/pool: %d %s", code, body)
	}
	if strings.Contains(body, "secret@example.com") {
		t.Fatalf("pool response leaked email: %s", body)
	}
	var pv PoolView
	if err := json.Unmarshal([]byte(body), &pv); err != nil {
		t.Fatal(err)
	}
	if pv.Codex == nil || len(pv.Codex.Accounts) != 2 {
		t.Fatalf("expected 2 codex accounts in /api/pool, got %+v", pv.Codex)
	}
	if pv.Codex.Accounts[0].ResetOptions == nil || pv.Codex.Accounts[0].ResetOptions.AvailableResets != 1 {
		t.Fatalf("expected reset options in /api/pool, got %+v", pv.Codex.Accounts[0].ResetOptions)
	}

	for _, path := range []string{"/api/pool", "/t3/quota.json"} {
		code, public := do("GET", path, "", false)
		if code != 200 || strings.Contains(public, "@") || !strings.Contains(public, "agy-one") {
			t.Fatalf("unexpected public response for %s", path)
		}
	}
	_, page := do("GET", "/api/pool", "", true)
	if !strings.Contains(page, `"agy/agy-one":"sky@example.org"`) || !strings.Contains(page, `"codex/default":"secret@example.com"`) {
		t.Fatal("page missing provider identities")
	}

	// Apply saves the selected threshold for either provider.
	if code, body := do("POST", "/api/accounts/agy-one/thresholds", `{"stop_5h":80}`, false); code != http.StatusForbidden {
		t.Fatalf("expected 403 without CSRF, got %d %s", code, body)
	}
	if code, body := do("POST", "/api/accounts/agy-one/thresholds", `{"stop_5h":80}`, true); code != http.StatusOK {
		t.Fatalf("agy thresholds: %d %s", code, body)
	}
	if code, body := do("POST", "/api/codex/accounts/default/thresholds", `{"stop_weekly":85}`, true); code != http.StatusOK {
		t.Fatalf("codex thresholds: %d %s", code, body)
	}

	// Verify thresholds persisted in pool.json and show up in GET /api/pool.
	_, body = do("GET", "/api/pool", "", false)
	if err := json.Unmarshal([]byte(body), &pv); err != nil {
		t.Fatal(err)
	}
	if pv.Accounts[0].Thresholds.Stop5h != 80 || pv.Accounts[0].Thresholds.StopWeekly != 98 {
		t.Fatalf("agy thresholds not reflected: %+v", pv.Accounts[0].Thresholds)
	}
	if pv.Codex.Accounts[0].Thresholds.StopWeekly != 85 || pv.Codex.Accounts[0].Thresholds.Stop5h != 90 {
		t.Fatalf("codex thresholds not reflected: %+v", pv.Codex.Accounts[0].Thresholds)
	}

	// T3 feed includes Codex accounts alongside Antigravity.
	code, t3Body := do("GET", "/t3/quota.json", "", false)
	if code != http.StatusOK || !strings.Contains(t3Body, "Codex · default") {
		t.Fatalf("GET /t3/quota.json: %d %s", code, t3Body)
	}
}

// codexSignInPage is a page over a Codex pool holding one account, work, that
// needs signing in, with the stand-in codex on PATH holding each sign-in at
// its prompt until gate exists.
func codexSignInPage(t *testing.T) (srv *Server, gate string) {
	t.Helper()
	fakecodex.Install(t)
	root := t.TempDir()
	gate = filepath.Join(root, "finish-sign-in")
	t.Setenv(fakecodex.GateEnv, gate)
	agyStore := agypool.Store{Root: filepath.Join(root, "agy-pool")}
	codexStore := codexpool.Store{Root: filepath.Join(root, "codex-pool")}
	now := time.Now().UTC()
	if err := codexStore.Update(now, func(cfg *codexpool.Config, st *codexpool.State) ([]codexpool.Event, error) {
		cfg.Accounts = []codexpool.Account{{Name: "work", Enabled: true, Automatic: true}, {Name: "spare", Priority: 1, Enabled: true, Automatic: true}}
		*st, _ = codexpool.Observe(*st, "work", "", codexpool.Outcome{Kind: accountpool.KindSignIn, Message: "not signed in"}, "", now)
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}
	srv, err := New(Options{Store: agyStore, CodexStore: &codexStore}, testPort)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.codexSignIns.stopAll)
	return srv, gate
}

func (s *Server) testDo(t *testing.T, method, path, body string) (int, string) {
	t.Helper()
	req := httptest.NewRequest(method, "http://127.0.0.1:4319"+path, strings.NewReader(body))
	req.Header.Set(csrfHeader, s.csrf)
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	return w.Code, w.Body.String()
}

// waitCodexSignIn polls the page's JSON, as the page does, until the sign-in
// id reaches phase, and returns the whole answer and the sign-in.
func waitCodexSignIn(t *testing.T, srv *Server, id, phase string) (string, PoolView, CodexSignInView) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		_, body := srv.testDo(t, "GET", "/api/pool", "")
		var pv PoolView
		if err := json.Unmarshal([]byte(body), &pv); err != nil {
			t.Fatal(err)
		}
		for _, s := range pv.Codex.SignIns {
			if s.ID == id && s.Phase == phase {
				return body, pv, s
			}
			if s.ID == id && time.Now().After(deadline) {
				t.Fatalf("sign-in %s stayed %+v, want phase %s", id, s, phase)
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("no sign-in %s on the page: %s", id, body)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// Signing in with a device code shows OpenAI's address and the one-time code
// as plain text, with no terminal escape anywhere on the page, then says the
// sign-in finished and shows the account signed in.
func TestCodexDeviceSignInShowsPlainAddressAndCode(t *testing.T) {
	srv, gate := codexSignInPage(t)
	code, body := srv.testDo(t, "POST", "/api/codex/sign-in", `{"account":"work","device":true}`)
	if code != http.StatusOK {
		t.Fatalf("start: %d %s", code, body)
	}
	var started CodexSignInView
	if err := json.Unmarshal([]byte(body), &started); err != nil {
		t.Fatal(err)
	}
	body, pv, s := waitCodexSignIn(t, srv, started.ID, "waiting_for_login")
	if pv.Codex.Accounts[0].SignIn != "needs_sign_in" {
		t.Fatalf("account before sign-in = %q", pv.Codex.Accounts[0].SignIn)
	}
	if strings.Contains(body, `\u001b`) || strings.ContainsRune(body, 0x1b) || strings.Contains(body, "[0m") {
		t.Fatalf("the page's answer carries terminal escapes: %s", body)
	}
	if !s.Device || s.Link != fakecodex.DeviceLink || s.UserCode != fakecodex.UserCode {
		t.Fatalf("sign-in shows %+v, want the device address and code", s)
	}
	if err := os.WriteFile(gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	_, pv, s = waitCodexSignIn(t, srv, started.ID, "done")
	if !s.Works || s.Message != "work: signed in and working." {
		t.Fatalf("finished sign-in = %+v", s)
	}
	if pv.Codex.Accounts[0].Name != "work" || pv.Codex.Accounts[0].SignIn != "signed_in" {
		t.Fatalf("account after sign-in = %+v", pv.Codex.Accounts[0])
	}
}

// The browser sign-in is the page's default; one runs at a time, since
// Codex's login server takes one local port, and a failure says why.
func TestCodexBrowserSignInIsDefaultAndOneAtATime(t *testing.T) {
	srv, _ := codexSignInPage(t)
	t.Setenv(fakecodex.FailEnv, "Error: the sign-in was refused")
	code, body := srv.testDo(t, "POST", "/api/codex/sign-in", `{"account":"work"}`)
	if code != http.StatusOK {
		t.Fatalf("start: %d %s", code, body)
	}
	var started CodexSignInView
	if err := json.Unmarshal([]byte(body), &started); err != nil {
		t.Fatal(err)
	}
	_, _, s := waitCodexSignIn(t, srv, started.ID, "waiting_for_login")
	if s.Device || s.Link != fakecodex.BrowserLink || s.UserCode != "" {
		t.Fatalf("sign-in shows %+v, want the browser address alone", s)
	}
	if code, body := srv.testDo(t, "POST", "/api/codex/sign-in", `{"account":"spare"}`); code != http.StatusConflict || !strings.Contains(body, "one browser sign-in at a time") {
		t.Fatalf("second browser sign-in: %d %s", code, body)
	}
	if code, body := srv.testDo(t, "POST", "/api/codex/sign-in", `{"account":"spare","device":true}`); code != http.StatusOK {
		t.Fatalf("device sign-in beside a browser one: %d %s", code, body)
	}
	if err := os.WriteFile(os.Getenv(fakecodex.GateEnv), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	_, _, s = waitCodexSignIn(t, srv, started.ID, "failed")
	if !strings.Contains(s.Message, "Error: the sign-in was refused") || strings.ContainsRune(s.Message, 0x1b) {
		t.Fatalf("failed sign-in says %q", s.Message)
	}
}

func TestPlanResetAndRefreshOnPage(t *testing.T) {
	fakecodex.Install(t)
	s := codexpool.Store{Root: t.TempDir()}
	if _, err := s.Add(t.Context(), codexpool.SignInIO{}, codexpool.AddOptions{Name: "blue"}); err != nil {
		t.Fatal(err)
	}
	page, err := New(Options{Store: agypool.Store{Root: t.TempDir()}, CodexStore: &s}, testPort)
	if err != nil {
		t.Fatal(err)
	}
	if err := page.refresh(); err != nil {
		t.Fatal(err)
	}
	post := func(action, body string) {
		t.Helper()
		if code, _ := page.testDo(t, "POST", "/api/codex/accounts/blue/"+action, body); code != 200 {
			t.Fatal(action, code)
		}
	}
	post("plan-reset", `{"credit_id":"rc_2","planned":true}`)
	if !page.cached.Load().Codex.Accounts[0].PlannedResets["rc_2"] {
		t.Fatal("mark missing from poll")
	}
	post("plan-reset", `{"credit_id":"rc_2","planned":false}`)
	if page.cached.Load().Codex.Accounts[0].PlannedResets["rc_2"] {
		t.Fatal("mark survived unmark")
	}
	if err := os.WriteFile(filepath.Join(s.AccountDir("blue"), "fake-spent"), []byte("1"), 0600); err != nil {
		t.Fatal(err)
	}
	post("refresh", "{}")
	if page.cached.Load().Codex.Groups[0].Spent != 1 {
		t.Fatal("manual read missed stop")
	}
	post("reset", "{}")
	a := page.cached.Load().Codex.Accounts[0]
	if a.ResetOptions.AvailableResets != 1 || a.Groups[0].State != "ready" {
		t.Fatal("claim did not refresh cached account")
	}
}

func TestScheduledResetOnServerRestartWithoutBrowser(t *testing.T) {
	fakecodex.Install(t)
	t.Setenv("FAKE_CODEX_EMAIL", "blue@example.invalid")
	t.Setenv("PEERAGENT_STATE_DIR", t.TempDir())
	s := codexpool.Store{Root: t.TempDir()}
	if _, err := s.Add(t.Context(), codexpool.SignInIO{}, codexpool.AddOptions{Name: "blue"}); err != nil {
		t.Fatal(err)
	}
	newServer := func() *Server {
		store := codexpool.Store{Root: s.Root}
		page, err := New(Options{Store: agypool.Store{Root: t.TempDir()}, CodexStore: &store}, testPort)
		if err != nil {
			t.Fatal(err)
		}
		return page
	}
	page := newServer()
	path := "/api/codex/accounts/blue/schedule-reset"
	for _, body := range []string{
		`{"credit_id":"rc_2","scheduled":true}`,
		`{"credit_id":"rc_2","scheduled":true,"confirm":"rc_1"}`,
		`{"credit_id":"rc_2","scheduled":true,"confirm":"rc_2","at":"2099-01-01T00:00:00Z"}`,
	} {
		if code, _ := page.testDo(t, "POST", path, body); code == 200 {
			t.Fatal("accepted invalid schedule")
		}
	}
	if code, _ := page.testDo(t, "POST", path, `{"credit_id":"rc_2","scheduled":true,"confirm":"rc_2"}`); code != 200 {
		t.Fatal(code)
	}
	now := time.Now().UTC()
	if err := s.Update(now, func(cfg *codexpool.Config, _ *codexpool.State) ([]codexpool.Event, error) {
		m := cfg.Accounts[0].ScheduledResets
		p := m["rc_2"]
		if p.ExpiresAt.Sub(p.At) != 15*time.Minute {
			t.Fatal("default retry margin")
		}
		p.At = now.Add(-time.Minute)
		m["rc_2"] = p
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	listener, err := Listen(0)
	if err != nil {
		t.Fatal(err)
	}
	restarted := newServer()
	done := make(chan error, 1)
	go func() { done <- restarted.Serve(ctx, listener) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(25 * time.Millisecond) {
		status, err := s.Snapshot(time.Now())
		if err != nil {
			t.Fatal(err)
		}
		// Snapshot reads the accounts before the events, so a claim landing
		// between the two shows its event first.
		if len(status.ResetEvents) == 1 && len(status.Accounts[0].ScheduledResets) == 0 {
			text := status.ResetEvents[0].Text
			if !strings.Contains(text, "rc_2 before expiry (late)") {
				t.Fatal("missing late claim")
			}
			return
		}
	}
	t.Fatal("missed schedule was not redeemed on startup")
}
