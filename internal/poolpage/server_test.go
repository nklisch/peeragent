package poolpage

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nklisch/peeragent/internal/agypool"
	"github.com/nklisch/peeragent/internal/gemini"
	"github.com/nklisch/peeragent/internal/testsupport/agystore"
	"github.com/nklisch/peeragent/internal/testsupport/fakeagy"
	"github.com/nklisch/peeragent/internal/testsupport/fakecodex"
)

const testPort = 4319

func TestMain(m *testing.M) {
	if strings.TrimSuffix(filepath.Base(os.Args[0]), ".exe") == "agy" {
		fakeagy.Main()
		return
	}
	if fakecodex.IsCodex() {
		fakecodex.Main()
		return
	}
	agypool.Notifier = nil
	os.Exit(m.Run())
}

// page is a server over a throwaway pool, with this test binary standing in
// for agy.
type page struct {
	t      *testing.T
	store  agypool.Store
	server *Server
	record string
}

func newPage(t *testing.T, script fakeagy.Script, names ...string) *page {
	t.Helper()
	root := t.TempDir()
	bin := filepath.Join(root, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	name := "agy"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	content, err := os.ReadFile(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, name), content, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("PEERAGENT_STATE_DIR", filepath.Join(root, "state"))
	t.Setenv("HOME", root)
	record := fakeagy.Use(t, root, script)
	store := agypool.New(filepath.Join(root, "pool"))
	for i, name := range names {
		if err := store.Prepare(name); err != nil {
			t.Fatal(err)
		}
		if err := store.Update(time.Now(), func(cfg *agypool.Config, _ *agypool.State) ([]agypool.Event, error) {
			cfg.Accounts = append(cfg.Accounts, agypool.Account{Name: name, Priority: i, Enabled: true, Automatic: true})
			return nil, nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	server, err := New(Options{Store: store}, testPort)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(server.signIns.stopAll)
	return &page{t: t, store: store, server: server, record: record}
}

// do sends a request as the page would, csrf true adding the page's value.
func (p *page) do(method, path, body string, csrf bool) (int, string) {
	p.t.Helper()
	req := httptest.NewRequest(method, "http://127.0.0.1:4319"+path, strings.NewReader(body))
	if csrf {
		req.Header.Set(csrfHeader, p.server.csrf)
	}
	w := httptest.NewRecorder()
	p.server.ServeHTTP(w, req)
	return w.Code, w.Body.String()
}

func (p *page) post(path, body string) string {
	p.t.Helper()
	code, out := p.do("POST", path, body, true)
	if code != http.StatusOK {
		p.t.Fatalf("POST %s: %d %s", path, code, out)
	}
	return out
}

func (p *page) view() PoolView {
	p.t.Helper()
	code, out := p.do("GET", "/api/pool", "", false)
	var view PoolView
	if code != http.StatusOK || json.Unmarshal([]byte(out), &view) != nil {
		p.t.Fatalf("GET /api/pool: %d %s", code, out)
	}
	return view
}

func (p *page) files() (agypool.Config, agypool.State) {
	p.t.Helper()
	cfg, st, err := p.store.Load()
	if err != nil {
		p.t.Fatal(err)
	}
	return cfg, st
}

func TestWritesNeedTheCSRFValueAndALoopbackHost(t *testing.T) {
	p := newPage(t, fakeagy.Script{}, "a")
	before, _ := os.ReadFile(filepath.Join(p.store.Root, "pool.json"))
	if code, _ := p.do("POST", "/api/accounts/a/disable", "", false); code != http.StatusForbidden {
		t.Fatalf("a write without the CSRF value: %d", code)
	}
	req := httptest.NewRequest("POST", "http://127.0.0.1:4319/api/accounts/a/disable", nil)
	req.Header.Set(csrfHeader, p.server.csrf)
	req.Header.Set("Origin", "http://evil.example")
	w := httptest.NewRecorder()
	p.server.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("a write from another origin: %d", w.Code)
	}
	if after, _ := os.ReadFile(filepath.Join(p.store.Root, "pool.json")); string(after) != string(before) {
		t.Fatalf("a refused write changed pool.json:\n%s", after)
	}
	for _, host := range []string{"evil.example:4319", "127.0.0.1:9999", "192.168.1.5:4319"} {
		req := httptest.NewRequest("GET", "http://"+host+"/api/pool", nil)
		w := httptest.NewRecorder()
		p.server.ServeHTTP(w, req)
		if w.Code != http.StatusMisdirectedRequest || w.Header().Get("Access-Control-Allow-Origin") != "" {
			t.Fatalf("host %s: %d", host, w.Code)
		}
	}
	// Control: the same write with the value, at localhost.
	req = httptest.NewRequest("POST", "http://localhost:4319/api/accounts/a/disable", nil)
	req.Header.Set(csrfHeader, p.server.csrf)
	w = httptest.NewRecorder()
	p.server.ServeHTTP(w, req)
	if cfg, _ := p.files(); w.Code != http.StatusOK || cfg.Accounts[0].Enabled {
		t.Fatalf("a good write: %d %s", w.Code, w.Body)
	}
	if code, out := p.do("GET", "/", "", false); code != http.StatusOK || !strings.Contains(out, p.server.csrf) {
		t.Fatalf("the page does not carry its CSRF value: %d", code)
	}
}

func TestEachAccountButtonChangesThePoolAsItsCommandDoes(t *testing.T) {
	p := newPage(t, fakeagy.Script{RequireSignIn: true}, "a", "b")
	p.post("/api/accounts/b/disable", "")
	p.post("/api/accounts/b/priority", `{"priority": 7}`)
	cfg, _ := p.files()
	if b := cfg.Accounts[1]; b.Enabled || b.Priority != 7 {
		t.Fatalf("b %+v", b)
	}
	p.post("/api/accounts/b/enable", "")
	if cfg, _ := p.files(); !cfg.Accounts[1].Enabled {
		t.Fatal("enable left b off")
	}

	// Test opens a session: this agy has no sign-in for a.
	out := p.post("/api/accounts/a/test", "")
	if _, st := p.files(); st.Accounts["a"].NeedsSignIn.IsZero() || !strings.Contains(out, "not signed in") {
		t.Fatalf("test: %s, state %+v", out, st.Accounts["a"])
	}

	if code, _ := p.do("POST", "/api/accounts/b/remove", `{"confirm": "a"}`, true); code != http.StatusBadRequest {
		t.Fatalf("remove with the wrong name typed: %d", code)
	}
	p.post("/api/accounts/b/remove", `{"confirm": "b"}`)
	if cfg, _ := p.files(); len(cfg.Accounts) != 1 || cfg.Has("b") {
		t.Fatalf("after remove: %+v", cfg.Accounts)
	}
	if _, err := os.Stat(p.store.AccountDir("b")); !os.IsNotExist(err) {
		t.Fatalf("b's folder is still there: %v", err)
	}
	kinds := []string{}
	for _, event := range p.view().Events {
		kinds = append(kinds, event.Kind)
	}
	if got := strings.Join(kinds, ","); got != "removed,needs_sign_in,enabled,priority,disabled" {
		t.Fatalf("events newest first: %s", got)
	}
}

// waitFor polls the page's view until a sign-in reaches one of phases.
func (p *page) waitFor(id string, phases ...string) SignInView {
	p.t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		for _, s := range p.view().SignIns {
			if s.ID == id && strings.Contains(strings.Join(phases, ","), s.Phase) {
				return s
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	p.t.Fatalf("sign-in %s never reached %v: %+v", id, phases, p.view().SignIns)
	return SignInView{}
}

func TestSignInFromThePageRelaysTheCodeThroughAPipe(t *testing.T) {
	p := newPage(t, fakeagy.Script{LoginCode: "4/right-code", RequireSignIn: true, LoginEmail: "Alt.Three@example.com"}, "main")
	var started SignInView
	_ = json.Unmarshal([]byte(p.post("/api/sign-in", `{}`)), &started)
	if code, _ := p.do("POST", "/api/sign-in", `{}`, true); code != http.StatusConflict {
		t.Fatalf("a second add at once: %d", code)
	}
	waiting := p.waitFor(started.ID, phaseCode)
	if waiting.Link != fakeagy.LoginLink || !waiting.Adding {
		t.Fatalf("waiting %+v", waiting)
	}
	// A copy's trailing newline is trimmed.
	p.post("/api/sign-in/"+started.ID+"/code", `{"code": " 4/right-code\r\n"}`)
	done := p.waitFor(started.ID, phaseDone, phaseFailed)
	if done.Phase != phaseDone || !done.Works || done.Account != "alt.three" || done.Link != "" {
		t.Fatalf("done %+v", done)
	}
	cfg, st := p.files()
	if !cfg.Has("alt.three") || !st.Accounts["alt.three"].NeedsSignIn.IsZero() {
		t.Fatalf("pool %+v state %+v", cfg.Accounts, st.Accounts)
	}
	// The sign-in, then the test on the same folder, both as a pool account.
	entries := fakeagy.Read(t, p.record)
	if len(entries) < 2 || !strings.Contains(strings.Join(entries[0].Args, " "), "--login") || entries[1].PID == 0 ||
		entries[0].SSHConnection == "" || filepath.Base(fakeagy.GeminiDir(entries[0].Args))[:5] != ".new-" {
		t.Fatalf("starts %+v", entries)
	}

	// Control: a wrong code fails the sign-in again and records it.
	_ = json.Unmarshal([]byte(p.post("/api/sign-in", `{"account": "main"}`)), &started)
	if code, _ := p.do("POST", "/api/sign-in", `{"account": "main"}`, true); code != http.StatusConflict {
		t.Fatalf("a second sign-in of main at once: %d", code)
	}
	p.waitFor(started.ID, phaseCode)
	p.post("/api/sign-in/"+started.ID+"/code", `{"code": "4/wrong"}`)
	if failed := p.waitFor(started.ID, phaseDone, phaseFailed); failed.Phase != phaseFailed || !failed.Retry || !strings.Contains(failed.Message, "Google refused that code") {
		t.Fatalf("wrong code: %+v", failed)
	}
	if events := p.view().Events; events[0].Kind != agypool.EventSignInFailed || events[0].Account != "main" {
		t.Fatalf("events %+v", events[:1])
	}
	if strings.Contains(strings.Join(fakeagy.Read(t, p.record)[len(entries)].Args, " "), "4/wrong") {
		t.Fatal("the code reached agy's arguments")
	}

	// The address Google landed on is taken in place of the code.
	_ = json.Unmarshal([]byte(p.post("/api/sign-in", `{"account": "main"}`)), &started)
	p.waitFor(started.ID, phaseCode)
	p.post("/api/sign-in/"+started.ID+"/code", `{"code": "https://antigravity.google/oauth-callback?code=4/right-code&state=s\n"}`)
	if landed := p.waitFor(started.ID, phaseDone, phaseFailed); landed.Phase != phaseDone || !landed.Works {
		t.Fatalf("address: %+v", landed)
	}

	// A cancelled sign-in stops agy and ends.
	_ = json.Unmarshal([]byte(p.post("/api/sign-in", `{"account": "main"}`)), &started)
	p.waitFor(started.ID, phaseCode)
	p.post("/api/sign-in/"+started.ID+"/cancel", "")
	if cancelled := p.waitFor(started.ID, phaseDone, phaseFailed); cancelled.Phase != phaseFailed {
		t.Fatalf("cancelled %+v", cancelled)
	}
}

func TestNoResponseCarriesACredential(t *testing.T) {
	p := newPage(t, fakeagy.Script{LoginCode: "4/code", RequireSignIn: true}, "a")
	var started SignInView
	_ = json.Unmarshal([]byte(p.post("/api/sign-in", `{"account": "a"}`)), &started)
	p.waitFor(started.ID, phaseCode)
	p.post("/api/sign-in/"+started.ID+"/code", `{"code": "4/code"}`)
	p.waitFor(started.ID, phaseDone)
	credential := filepath.Join(p.store.AccountDir("a"), "antigravity-acp", "antigravity-oauth-token")
	if _, err := os.Stat(credential); err != nil {
		t.Fatalf("the fake sign-in left no credential to look for: %v", err)
	}
	var bodies []string
	for _, path := range []string{"/", "/app.js", "/app.css", "/api/pool", "/t3/quota.json"} {
		_, out := p.do("GET", path, "", false)
		bodies = append(bodies, out)
	}
	for _, route := range []string{"/api/accounts/a/test", "/api/accounts/a/priority", "/api/sign-in/" + started.ID + "/code"} {
		_, out := p.do("POST", route, `{"priority": 1, "code": "x"}`, true)
		bodies = append(bodies, out)
	}
	for i, body := range bodies {
		// "token" alone is the page's word for model tokens spent; a
		// credential would show as its file's name, its content or OAuth's
		// own field names.
		if strings.Contains(body, "antigravity-oauth-token") || strings.Contains(body, "fake sign-in") || strings.Contains(body, "access_token") || strings.Contains(body, "refresh_token") || strings.Contains(strings.ToLower(body), "oauth-token") {
			t.Fatalf("response %d carries a credential or its name:\n%s", i, body)
		}
	}
}

// mixedPool writes three accounts in mixed states: a ready and active, with
// agy's readings (Gemini read from a job's agy 8 minutes ago, Opus low from
// a probe), b spent for Gemini models and cooling, c waiting for sign-in.
func mixedPool(t *testing.T, store agypool.Store, now time.Time) {
	t.Helper()
	if err := store.Update(now, func(cfg *agypool.Config, st *agypool.State) ([]agypool.Event, error) {
		cfg.Accounts = []agypool.Account{
			{Name: "a", Priority: 0, Enabled: true, Automatic: true, T3Instance: "antigravity-a"},
			{Name: "b", Priority: 1, Enabled: true, Automatic: true},
			{Name: "c", Priority: 2, Enabled: true, Automatic: true},
		}
		st.Active = map[string]string{gemini.QuotaGroupGemini: "a"}
		*st, _ = agypool.Observe(*st, "b", "gemini-4-neon", gemini.Outcome{Kind: gemini.KindQuota, ResetsAt: now.Add(2 * time.Hour), QuotaGroup: gemini.QuotaGroupGemini, Message: "Individual quota reached. Resets in 2h0m0s.", ResetFrom: gemini.ResetFromStop}, "", now)
		*st, _ = agypool.Observe(*st, "b", "claude-opus-5-5", gemini.Outcome{Kind: gemini.KindBusy, RetryDelay: 3 * time.Minute, Message: "busy (429)"}, "", now)
		*st, _ = agypool.Observe(*st, "c", "", gemini.Outcome{Kind: gemini.KindSignIn, Message: "sign-in rejected (401)"}, "", now)
		*st = agypool.ApplyQuota(*st, "a", agypool.Readings{Groups: map[string]agypool.GroupQuota{
			gemini.QuotaGroupGemini: {Windows: []agypool.Window{
				{ID: "gemini-weekly", Window: "weekly", Fraction: 0.846, ResetAt: now.Add(6*24*time.Hour + 6*time.Hour)},
				{ID: "gemini-5h", Window: "5h", Fraction: 0.953, ResetAt: now.Add(2*time.Hour + 12*time.Minute)}}}}, Banked: 1},
			agypool.QuotaFromJob, now.Add(-8*time.Minute))
		*st = agypool.ApplyQuota(*st, "a", agypool.Readings{Groups: map[string]agypool.GroupQuota{
			gemini.QuotaGroupNonGoogle: {Windows: []agypool.Window{
				{ID: "3p-weekly", Window: "weekly", Fraction: 0.30, ResetAt: now.Add(6 * 24 * time.Hour)},
				{ID: "3p-5h", Window: "5h", Fraction: 0.08, ResetAt: now.Add(2*time.Hour + 5*time.Minute)}}}}, Banked: 1},
			agypool.QuotaFromProbe, now.Add(-2*time.Minute))
		// b ran out of Gemini quota an hour ago; the reset before was 6
		// hours ago.
		state := st.Accounts["b"]
		group := state.Groups[gemini.QuotaGroupGemini]
		group.Resets = append([]agypool.Reset{{At: now.Add(-6 * time.Hour), Told: now.Add(-8 * time.Hour)}}, group.Resets...)
		state.Groups[gemini.QuotaGroupGemini] = group
		st.Accounts["b"] = state
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"a", "b", "c"} {
		if err := store.Prepare(name); err != nil {
			t.Fatal(err)
		}
	}
	at := func(d time.Duration) time.Time { return now.Add(-d) }
	stores := map[string][]agystore.Generation{
		"a": {
			{Idx: 0, ModelID: 1532, Model: "Gemini 4 Neon", At: at(40 * time.Minute), Usage: agystore.Usage{ModelID: 1532, Input: 180_000, Cached: 1_050_000, Output: 22_000, ID: "a-1"}},
			{Idx: 1, ModelID: 1402, At: at(3 * time.Hour), Usage: agystore.Usage{ModelID: 1402, Input: 64_000, Cached: 310_000, Output: 9_500, ID: "a-2"}},
		},
		"b": {
			{Idx: 0, ModelID: 1532, Model: "Gemini 4 Neon", At: at(3 * time.Hour), Usage: agystore.Usage{ModelID: 1532, Input: 900_000, Cached: 4_100_000, Output: 120_000, ID: "b-1"}},
		},
	}
	for name, generations := range stores {
		if err := agystore.Write(filepath.Join(agypool.ConversationsDir(store.AccountDir(name)), "conv-"+name+".db"), generations, nil); err != nil {
			t.Fatal(err)
		}
	}
}

// TestWriteThePageFixture writes the mixed pool to PEERAGENT_PAGE_FIXTURE_DIR
// for looking at the page by eye; without it, it does nothing.
func TestWriteThePageFixture(t *testing.T) {
	dir := os.Getenv("PEERAGENT_PAGE_FIXTURE_DIR")
	if dir == "" {
		t.Skip("PEERAGENT_PAGE_FIXTURE_DIR names where to write the fixture")
	}
	t.Setenv("HOME", t.TempDir())
	mixedPool(t, agypool.New(dir), time.Now().UTC())
}

func TestThePageViewShowsEachAccountsState(t *testing.T) {
	p := newPage(t, fakeagy.Script{})
	mixedPool(t, p.store, time.Now().UTC())
	view := p.view()
	states := map[string]string{}
	for _, account := range view.Accounts {
		for _, group := range account.Groups {
			states[account.Name+"/"+group.Group] = group.State
		}
	}
	want := map[string]string{
		"a/gemini": "ready", "a/non-google": "ready",
		"b/gemini": "spent", "b/non-google": "cooling",
		"c/gemini": "needs_sign_in", "c/non-google": "needs_sign_in",
	}
	if agypool.QuotaReadable() {
		want["a/non-google"] = "at_limit"
	}
	for key, state := range want {
		if states[key] != state {
			t.Fatalf("%s is %q, want %q (all %v)", key, states[key], state, states)
		}
	}
	if g := view.Groups[0]; g.Ready != 1 || g.Spent != 1 || g.SignIn != 1 || g.Active != "a" {
		t.Fatalf("gemini group %+v", g)
	}
	spend := view.Spend["b"]
	if len(spend) != 2 || spend[0].Group != gemini.QuotaGroupGemini || spend[0].LastRanOut != 5_120_000 || spend[0].Total() != 5_120_000 || !spend[0].SinceReset {
		t.Fatalf("b's spend %+v", spend)
	}
	if a := view.Spend["a"]; a[0].Input != 180_000 || a[0].SinceReset || a[1].Output != 9_500 || len(view.Spend["c"]) != 2 || view.SpendProblems != nil {
		t.Fatalf("a's spend %+v, c's %+v, problems %v", a, view.Spend["c"], view.SpendProblems)
	}
	if view.SignIns == nil || view.Events == nil {
		t.Fatal("empty lists must be lists for the page")
	}
}

// TestTheT3FeedDecodesAsT3Reads checks the feed against the rules of T3
// Code's HttpQuotaResponse: version 1; accounts with a non-blank id and
// label and an optional instance id; windows with a non-blank id and label,
// kind one of session, weekly, monthly or other, usedPercent within 0..100
// and an optional ISO time.
func TestTheT3FeedDecodesAsT3Reads(t *testing.T) {
	p := newPage(t, fakeagy.Script{})
	now := time.Now().UTC()
	mixedPool(t, p.store, now)
	_, out := p.do("GET", "/t3/quota.json", "", false)
	var raw map[string]any
	if err := json.Unmarshal([]byte(out), &raw); err != nil {
		t.Fatal(err)
	}
	if raw["version"] != float64(1) {
		t.Fatalf("version %v", raw["version"])
	}
	nonBlank := func(v any) bool { s, ok := v.(string); return ok && strings.TrimSpace(s) == s && s != "" }
	windows := map[string][]map[string]any{}
	instances := map[string]any{}
	for _, item := range raw["accounts"].([]any) {
		account := item.(map[string]any)
		if !nonBlank(account["id"]) || !nonBlank(account["label"]) {
			t.Fatalf("account %v", account)
		}
		if id, ok := account["providerInstanceId"]; ok && !nonBlank(id) {
			t.Fatalf("instance %v", id)
		}
		instances[account["id"].(string)] = account["providerInstanceId"]
		list, ok := account["windows"].([]any)
		if !ok {
			t.Fatalf("windows must be a list: %v", account)
		}
		for _, w := range list {
			window := w.(map[string]any)
			kind, _ := window["kind"].(string)
			used, isNumber := window["usedPercent"].(float64)
			if !nonBlank(window["id"]) || !nonBlank(window["label"]) || !strings.Contains("session weekly monthly other", kind) || kind == "" || !isNumber || used < 0 || used > 100 {
				t.Fatalf("window %v", window)
			}
			if at, ok := window["resetsAt"]; ok {
				if _, err := time.Parse(time.RFC3339, at.(string)); err != nil {
					t.Fatalf("resetsAt %v", at)
				}
			}
			windows[account["id"].(string)] = append(windows[account["id"].(string)], window)
		}
	}
	// A ready group carries the share agy reported used; a group agy has not
	// reported has no window, and an account with neither has none at all.
	// A host that reads no quota from agy has no reading to show for a.
	if !agypool.QuotaReadable() {
		if len(windows["a"]) != 0 || instances["a"] != "antigravity-a" || instances["b"] != nil {
			t.Fatalf("a without quota reads: %v %v", windows["a"], instances)
		}
	} else if a := windows["a"]; len(a) != 5 || a[4]["label"] != "Opus spent" || a[0]["usedPercent"] != 15.4 || a[0]["kind"] != "weekly" || a[1]["usedPercent"] != 4.7 || a[1]["kind"] != "session" || a[3]["usedPercent"] != float64(92) || a[0]["resetsAt"] == nil || instances["a"] != "antigravity-a" || instances["b"] != nil {
		t.Fatalf("a: %v %v", windows["a"], instances)
	}
	if b := windows["b"]; len(b) != 2 || b[0]["label"] != "Gemini spent" || b[0]["usedPercent"] != float64(100) || b[1]["label"] != "Opus cooling" {
		t.Fatalf("b: %v", b)
	}
	if len(windows["c"]) != 0 {
		t.Fatalf("c: %v", windows["c"])
	}
}

func TestConcurrentPageWritesAllLandUnderTheLock(t *testing.T) {
	names := []string{"a", "b", "c", "d", "e", "f"}
	p := newPage(t, fakeagy.Script{}, names...)
	var wg sync.WaitGroup
	for i, name := range names {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req := httptest.NewRequest("POST", "http://127.0.0.1:4319/api/accounts/"+name+"/priority", strings.NewReader(`{"priority": `+string(rune('0'+i+1))+`}`))
			req.Header.Set(csrfHeader, p.server.csrf)
			p.server.ServeHTTP(httptest.NewRecorder(), req)
		}()
	}
	wg.Wait()
	cfg, _ := p.files()
	for i, account := range cfg.Accounts {
		if account.Priority != i+1 {
			t.Fatalf("a write was lost: %+v", cfg.Accounts)
		}
	}
	if events := p.view().Events; len(events) != len(names) {
		t.Fatalf("%d events for %d writes", len(events), len(names))
	}
}

func TestListenIsLoopbackOnly(t *testing.T) {
	listener, err := Listen(0)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	if host, _, _ := strings.Cut(listener.Addr().String(), ":"); host != "127.0.0.1" {
		t.Fatalf("listening on %s", listener.Addr())
	}
}

// A reading too old to count, or whose window has reset, sends no window: T3
// would show a used share nobody read lately.
func TestTheT3FeedSendsOnlyReadingsThatCount(t *testing.T) {
	for _, tc := range []struct {
		name    string
		stale   bool
		windows int
	}{{"stale", true, 0}, {"control: fresh", false, 1}} {
		t.Run(tc.name, func(t *testing.T) {
			status := agypool.Status{Accounts: []agypool.AccountStatus{{Name: "a", Groups: []agypool.AccountGroupStatus{{
				Group: gemini.QuotaGroupGemini, State: "ready",
				Quota: &agypool.QuotaView{Quota: agypool.Quota{Windows: []agypool.Window{{Window: "5h", Fraction: 0, ResetAt: time.Now().Add(-time.Hour)}}, ReadAt: time.Now().Add(-2 * time.Hour)}, Stale: tc.stale},
			}}}}}
			feed := T3Feed(agypool.Config{}, status)
			if got := len(feed.Accounts[0].Windows); got != tc.windows {
				t.Fatalf("windows %d, want %d", got, tc.windows)
			}
		})
	}
}

func TestCachedPageTracksExternalUpdates(t *testing.T) {
	p := newPage(t, fakeagy.Script{}, "a")
	s := p.server
	if err := s.refresh(); err != nil {
		t.Fatal(err)
	}
	if _, err := p.store.SetEnabled("a", false); err != nil {
		t.Fatal(err)
	}
	if !p.view().Accounts[0].Enabled {
		t.Fatal("request bypassed memory snapshot")
	}
	if err := s.refresh(); err != nil {
		t.Fatal(err)
	}
	v := p.view()
	if v.Accounts[0].Enabled || len(v.Events) == 0 || v.Events[0].Kind != agypool.EventDisabled {
		t.Fatal("external event missing")
	}
	mixedPool(t, p.store, time.Now().UTC())
	if err := s.refresh(); err != nil {
		t.Fatal(err)
	}
	for _, a := range p.view().Accounts {
		for _, g := range a.Groups {
			if g.Quota != nil {
				return
			}
		}
	}
	t.Fatal("external readings missing")
}

func TestOnlyConfiguredCenterCanFrameAccounts(t *testing.T) {
	p := newPage(t, fakeagy.Script{})
	const origin = "http://127.0.0.1:8473"
	const embedded = "/?cc_frame=agents&cc_origin=" + origin
	check := func(path, parent string) {
		t.Helper()
		w := httptest.NewRecorder()
		p.server.ServeHTTP(w, httptest.NewRequest("GET", "http://127.0.0.1:4319"+path, nil))
		if !strings.HasSuffix(w.Header().Get("Content-Security-Policy"), "frame-ancestors "+parent) ||
			(w.Header().Get("X-Frame-Options") == "DENY") != (parent == "'none'") {
			t.Fatal(w.Header())
		}
	}
	check(embedded, "'none'")
	p.server.opts.Center.Origin = origin
	check(embedded, origin)
	check("/", "'none'")
	check(embedded+"0", "'none'")
	check("/?cc_frame=*&cc_origin="+origin, "'none'")
}

func TestAssignmentRecord(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pick")
	if runtime.GOOS == "windows" {
		path += ".cmd"
	}
	request := func(program string, token bool, origin string, want int) {
		t.Helper()
		server, err := New(Options{Center: Center{ModelPick: program}}, testPort)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest("GET", "http://127.0.0.1:4319/api/assignments", nil)
		if token {
			req.Header.Set(csrfHeader, server.csrf)
		}
		req.Header.Set("Origin", origin)
		w := httptest.NewRecorder()
		server.ServeHTTP(w, req)
		if w.Code != want || (want == 200 && strings.TrimSpace(w.Body.String()) != "{}") {
			t.Fatalf("got %d, want %d", w.Code, want)
		}
	}
	script := func(body string) {
		t.Helper()
		prefix := "#!/bin/sh\n"
		if runtime.GOOS == "windows" {
			prefix = "@echo off\r\n"
		}
		if err := os.WriteFile(path, []byte(prefix+body+"\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	request("", true, "", 404)
	request(path, false, "", 403)
	request(path, true, "https://example.org", 403)
	script("echo bad")
	request(path, true, "", 503)
	script("echo {}")
	request(path, true, "http://127.0.0.1:4319", 200)
	if runtime.GOOS != "windows" {
		// Even a successful wrapper must fail the read if a descendant holds its output open.
		script("sleep 4 & echo {}")
		request(path, true, "", 503)
	}
}

func TestTheServedPageAnswersBeforeTokenSpendIsRead(t *testing.T) {
	p := newPage(t, fakeagy.Script{})
	mixedPool(t, p.store, time.Now().UTC())
	srv, err := New(Options{Store: p.store}, testPort)
	if err != nil {
		t.Fatal(err)
	}
	srv.serving = true
	if err := srv.refresh(); err != nil {
		t.Fatal(err)
	}
	if v := srv.cached.Load(); len(v.Accounts) != 3 || v.Spend == nil || len(v.Spend) != 0 {
		t.Fatalf("a refresh waited for the token spend: %+v", v.Spend)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go srv.watchSpend(ctx)
	time.Sleep(200 * time.Millisecond)
	if srv.spendRead.Load() != nil {
		t.Fatal("token spend was read though nobody looks at the page")
	}
	srv.pool(httptest.NewRecorder(), httptest.NewRequest("GET", "http://127.0.0.1:4319/api/pool", nil))
	for deadline := time.Now().Add(10 * time.Second); srv.spendRead.Load() == nil; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("token spend was never read")
		}
	}
	if err := srv.refresh(); err != nil {
		t.Fatal(err)
	}
	if spend := srv.cached.Load().Spend["b"]; len(spend) != 2 || spend[0].Total() != 5_120_000 {
		t.Fatalf("b's spend %+v", spend)
	}
}
