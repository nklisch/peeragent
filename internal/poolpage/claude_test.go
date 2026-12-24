package poolpage

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nklisch/peeragent/internal/accountpool"
	"github.com/nklisch/peeragent/internal/agypool"
	"github.com/nklisch/peeragent/internal/browserprofile"
	"github.com/nklisch/peeragent/internal/claudepool"
)

func TestClaudeOverviewAndDetails(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	t.Setenv("PEERAGENT_STATE_DIR", filepath.Join(dir, "jobs"))
	t.Setenv("PEERAGENT_CLAUDE_POOL_DIR", filepath.Join(dir, "claude"))
	store, err := claudepool.Open()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	err = store.Update(now, func(cfg *accountpool.Config, st *accountpool.State) ([]accountpool.Event, error) {
		// The fixture supplies a fresh probe below. Keep page polling from
		// asking for a real login in an empty directory.
		st.Accounts = map[string]accountpool.AccountState{"blue": {QuotaProbedAt: now}}
		cfg.Accounts = []accountpool.Account{{Name: "blue", Enabled: true, Automatic: true}, {Name: "gray"}}
		return nil, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	windows := []accountpool.Window{{ID: "weekly", Window: "weekly", Fraction: .52, ResetAt: now.Add(time.Hour)}, {ID: "fable", Window: "fable", Fraction: .14, ResetAt: now.Add(2 * time.Hour)}}
	if err = store.KeepReadings("blue", accountpool.Readings{Groups: map[string]accountpool.GroupQuota{"claude": {Windows: windows}}}, "probe", now); err != nil {
		t.Fatal(err)
	}
	srv, err := New(Options{Store: agypool.Store{Root: filepath.Join(dir, "agy")}, ClaudeStore: &store}, 4319)
	if err != nil {
		t.Fatal(err)
	}
	for name, profile := range map[string]string{"blue": `{"emailAddress":"blue@example.org","displayName":"Backup"}`, "gray": `{"displayName":"Gray Sky"}`} {
		home := store.ManagedAccountDir(name)
		if err := os.MkdirAll(home, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(home, ".claude.json"), []byte(`{"oauthAccount":`+profile+`}`), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := srv.refresh(); err != nil {
		t.Fatal(err)
	}
	for path, parts := range map[string][]string{
		"/":                       {`"claude/blue":"blue@example.org"`, `"claude/gray":"Gray Sky"`, `id="claude-section"`, "Routing preview", `id="claude-routes"`, "How limits work", `id="claude-cards"`},
		"/app.js":                 {`el("details", { class: "account"`, `el("summary", { class: "overview"`, "Gateway on", "last served by", "Recent jobs", "Usage history", "Use for Fable", "Claim reset", "Usage unavailable"},
		"/api/detail/claude/blue": {`"window":"fable"`, `"fraction":0.14`},
	} {
		code, body := srv.testDo(t, "GET", path, "")
		for _, part := range parts {
			if code != 200 || !strings.Contains(body, part) {
				t.Fatalf("%s missing %q", path, part)
			}
		}
	}
	get := func() *claudepool.View {
		_, body := srv.testDo(t, "GET", "/api/pool", "")
		var pv PoolView
		if json.Unmarshal([]byte(body), &pv) != nil || pv.Claude == nil || len(pv.Claude.Accounts) != 2 || strings.Contains(body, store.Root) {
			t.Fatal("invalid Claude pool response")
		}
		return pv.Claude
	}
	v := get()
	a := v.Accounts[0]
	if a.Name != "blue" || v.Routes["fable"] != "blue" || a.Limits["5h"] != 90 || a.Limits["weekly"] != 98 || a.Groups[0].Quota.Windows[1].Fraction != .14 || v.Accounts[1].Groups[0].Quota != nil {
		t.Fatal(v)
	}
	if code, _ := srv.testDo(t, "POST", "/api/claude/accounts/blue/limit", `{"window":"fable","limit":86}`); code != 200 {
		t.Fatal(code)
	}
	if v = get(); v.Routes["fable"] != "" || v.Routes["claude"] != "blue" {
		t.Fatal(v.Routes)
	}
	if v.Accounts[0].Groups[0].State != "ready" {
		t.Fatal("model stop marked account spent")
	}
	for _, order := range v.Orders {
		p := order.Entries[0]
		if order.Group == "fable" {
			if p.State != "spent" || p.Reason != "fable limit until" {
				t.Fatal(p)
			}
		} else if p.State != "ready" {
			t.Fatal(order)
		}
	}
	if code, _ := srv.testDo(t, "POST", "/api/claude/accounts/blue/mark-canceled", "{}"); code != 200 {
		t.Fatal(code)
	}
	v = get()
	if a := v.Accounts[0]; !a.Canceled || a.Enabled || v.Routes["claude"] != "" || v.Choose("opus", "", "blue") != "" {
		t.Fatal("canceled subscription still routable", a)
	}
	if code, _ := srv.testDo(t, "POST", "/api/claude/accounts/blue/enable", "{}"); code != 200 {
		t.Fatal(code)
	}
	v = get()
	if a := v.Accounts[0]; a.Canceled || !a.Enabled || v.Routes["claude"] != "blue" || a.Limits["fable"] != 86 {
		t.Fatal("restoring a subscription should keep its settings", a)
	}
}

func TestClaudeRenewalsPagePrivacyAndErrors(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	t.Setenv("PEERAGENT_STATE_DIR", filepath.Join(dir, "jobs"))
	claudeRoot := filepath.Join(dir, "claude")
	t.Setenv("PEERAGENT_CLAUDE_POOL_DIR", claudeRoot)
	store, err := claudepool.Open()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, time.December, 15, 11, 0, 0, 0, time.Local)
	if err := store.Update(now.UTC(), func(cfg *accountpool.Config, st *accountpool.State) ([]accountpool.Event, error) {
		st.Accounts = map[string]accountpool.AccountState{"slot-a": {QuotaProbedAt: now.UTC()}}
		cfg.Accounts = []accountpool.Account{
			{Name: "slot-a", Enabled: true, Automatic: true},
			{Name: "slot-b", Enabled: true, Automatic: true},
			{Name: "slot-c", Enabled: true, Automatic: true},
			{Name: "slot-d", Enabled: true, Automatic: true},
		}
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}
	// The renewal clock is fixed. Background store writes prune reset
	// deadlines using wall time, so use a reading with no reported reset.
	windows := []accountpool.Window{{ID: "weekly", Window: "weekly", Fraction: .6}}
	if err := store.KeepReadings("slot-a", accountpool.Readings{Groups: map[string]accountpool.GroupQuota{"claude": {Windows: windows}}}, "probe", now.UTC()); err != nil {
		t.Fatal(err)
	}

	srv, err := New(Options{
		Store:       agypool.Store{Root: filepath.Join(dir, "agy")},
		ClaudeStore: &store,
		Now:         func() time.Time { return now },
	}, 4319)
	if err != nil {
		t.Fatal(err)
	}

	// Missing renewals.json: page and routing stay clean with no error.
	if err := srv.refresh(); err != nil {
		t.Fatal(err)
	}
	code, authBody := srv.testDo(t, "GET", "/api/pool", "")
	if code != 200 || strings.Contains(authBody, "claude_renewals") {
		t.Fatalf("missing file: %d %s", code, authBody)
	}

	// Populate confirmed, estimated (rolled forward), and check-billing entries; leave slot-d empty.
	for label, entry := range map[string]claudepool.RenewalEntry{
		"slot-a": {Date: "2027-01-31", Event: claudepool.RenewalEventRenews, Cadence: claudepool.RenewalCadenceMonthly, Checked: "2026-12-15"},
		"slot-b": {Date: "2026-11-30", Event: claudepool.RenewalEventRenews, Cadence: claudepool.RenewalCadenceMonthly, Checked: "2026-11-01"},
		"slot-c": {Date: "2026-12-10", Event: claudepool.RenewalEventEnds, Cadence: claudepool.RenewalCadenceMonthly, Checked: "2026-11-15"},
	} {
		if _, err := store.SetRenewal(label, entry); err != nil {
			t.Fatal(err)
		}
	}
	if err := srv.refresh(); err != nil {
		t.Fatal(err)
	}

	// Initial page HTML and authenticated /api/pool include evaluated renewals.
	code, pageBody := srv.testDo(t, "GET", "/", "")
	if code != 200 || !strings.Contains(pageBody, `"claude_renewals"`) || !strings.Contains(pageBody, `"days_until":47`) || !strings.Contains(pageBody, `"estimated":true`) || !strings.Contains(pageBody, `"check_billing":true`) {
		t.Fatalf("page missing renewals: %d", code)
	}
	code, authBody = srv.testDo(t, "GET", "/api/pool", "")
	if code != 200 || !strings.Contains(authBody, `"claude_renewals"`) {
		t.Fatalf("authenticated /api/pool missing renewals: %d %s", code, authBody)
	}
	var pagePayload struct {
		ClaudeRenewals map[string]claudepool.RenewalView `json:"claude_renewals"`
	}
	if err := json.Unmarshal([]byte(authBody), &pagePayload); err != nil {
		t.Fatal(err)
	}
	if r := pagePayload.ClaudeRenewals["slot-a"]; r.DaysUntil != 47 || r.Estimated || r.CheckBilling {
		t.Fatalf("slot-a: %+v", r)
	}
	if r := pagePayload.ClaudeRenewals["slot-b"]; r.NextDate != "2026-12-30" || r.DaysUntil != 15 || !r.Estimated {
		t.Fatalf("slot-b: %+v", r)
	}
	if r := pagePayload.ClaudeRenewals["slot-c"]; r.NextDate != "2026-12-10" || !r.CheckBilling {
		t.Fatalf("slot-c: %+v", r)
	}
	if _, ok := pagePayload.ClaudeRenewals["slot-d"]; ok {
		t.Fatal("slot-d should have no renewal entry")
	}

	// Unauthenticated /api/pool, /t3/quota.json, /api/detail, and /center.js never expose renewals.
	p := &page{t: t, server: srv}
	for _, path := range []string{"/api/pool", "/t3/quota.json", "/api/detail/claude/slot-a", "/center.js"} {
		code, body := p.do("GET", path, "", false)
		if code != 200 {
			t.Fatalf("GET %s: %d", path, code)
		}
		if strings.Contains(body, "claude_renewals") || strings.Contains(body, "2027-01-31") || strings.Contains(body, "check_billing") {
			t.Fatalf("GET %s leaked renewal data: %s", path, body)
		}
	}

	// Invalid renewals.json keeps pool page, quota, and routing working while reporting the file error to the page only.
	if err := os.WriteFile(store.RenewalsPath(), []byte(`{"slot-a": {"date": "2027-02-30", "event": "renews"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := srv.refresh(); err != nil {
		t.Fatalf("refresh should succeed on invalid renewals.json: %v", err)
	}
	code, authBody = srv.testDo(t, "GET", "/api/pool", "")
	if code != 200 || !strings.Contains(authBody, `"claude_renewals_error"`) || !strings.Contains(authBody, "expected YYYY-MM-DD") || strings.Contains(authBody, claudeRoot) {
		t.Fatalf("invalid renewals auth response: %d %s", code, authBody)
	}
	if !strings.Contains(authBody, `"routes":{"claude":"slot-a"`) {
		t.Fatalf("routing broken on invalid renewals.json: %s", authBody)
	}
	_, unauthBody := p.do("GET", "/api/pool", "", false)
	if strings.Contains(unauthBody, "claude_renewals_error") {
		t.Fatalf("unauthenticated /api/pool leaked renewals error: %s", unauthBody)
	}
}

func TestClaudeSavedResetsAreNotedOnThePage(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	t.Setenv("PEERAGENT_STATE_DIR", filepath.Join(dir, "jobs"))
	t.Setenv("PEERAGENT_CLAUDE_POOL_DIR", filepath.Join(dir, "claude"))
	store, err := claudepool.Open()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if err := store.Update(now, func(cfg *accountpool.Config, st *accountpool.State) ([]accountpool.Event, error) {
		st.Accounts = map[string]accountpool.AccountState{"blue": {QuotaProbedAt: now}}
		cfg.Accounts = []accountpool.Account{{Name: "blue", Enabled: true, Automatic: true}}
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}
	srv, err := New(Options{Store: agypool.Store{Root: filepath.Join(dir, "agy")}, ClaudeStore: &store}, 4319)
	if err != nil {
		t.Fatal(err)
	}
	saved := func() *claudepool.View {
		if err := srv.refresh(); err != nil {
			t.Fatal(err)
		}
		_, body := srv.testDo(t, "GET", "/api/pool", "")
		var pv PoolView
		if err := json.Unmarshal([]byte(body), &pv); err != nil {
			t.Fatal(err)
		}
		return pv.Claude
	}
	post := func(want int, action, body string) {
		t.Helper()
		if code, said := srv.testDo(t, "POST", "/api/claude/accounts/blue/"+action, body); code != want {
			t.Fatal(action, code, said)
		}
	}
	post(400, "reset-note", `{"refills":"weekly","expires_at":"2020-01-01T00:00:00Z"}`)
	post(200, "reset-note", `{"refills":"weekly","expires_at":"`+now.Add(time.Hour).Format(time.RFC3339)+`"}`)
	v := saved()
	if v.Saved.Total != 1 || len(v.Accounts[0].SavedResets.Resets) != 1 {
		t.Fatalf("%+v", v.Saved)
	}
	id := v.Accounts[0].SavedResets.Resets[0].ID
	post(400, "reset-used", `{"id":"`+id+`"}`)
	post(200, "reset-used", `{"id":"`+id+`","used":true}`)
	if v = saved(); v.Saved.Total != 0 {
		t.Fatalf("%+v", v.Saved)
	}
	post(200, "reset-used", `{"id":"`+id+`","used":false}`)
	if v = saved(); v.Saved.Total != 1 {
		t.Fatalf("%+v", v.Saved)
	}
}

func TestClaudeAccountOpenEndpoint(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PEERAGENT_STATE_DIR", filepath.Join(dir, "state"))
	t.Setenv("PEERAGENT_CLAUDE_POOL_DIR", filepath.Join(dir, "claude"))
	store, err := claudepool.Open()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if err := store.Update(now, func(cfg *accountpool.Config, _ *accountpool.State) ([]accountpool.Event, error) {
		cfg.Accounts = []accountpool.Account{{Name: "blue", Enabled: true, Automatic: true}}
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}

	var opened []string
	srv, err := New(Options{
		Store:       agypool.Store{Root: filepath.Join(dir, "agy")},
		ClaudeStore: &store,
		ClaudeOpen: func(account string) (claudepool.OpenTarget, error) {
			opened = append(opened, account)
			return claudepool.OpenTarget{Name: account}, nil
		},
	}, 4319)
	if err != nil {
		t.Fatal(err)
	}

	// CSRF required.
	p := &page{t: t, server: srv}
	if code, _ := p.do("POST", "/api/claude/accounts/blue/open", "{}", false); code != 403 {
		t.Fatalf("without CSRF: got %d, want 403", code)
	}

	// Authorized call opens the dedicated browser window.
	code, body := srv.testDo(t, "POST", "/api/claude/accounts/blue/open", "{}")
	if code != 200 || !strings.Contains(body, "Opened claude.ai") || len(opened) != 1 || opened[0] != "blue" {
		t.Fatalf("open: code=%d body=%s opened=%q", code, body, opened)
	}

	// app.js calls /open from the Use on claude.ai dialog.
	code, js := srv.testDo(t, "GET", "/app.js", "")
	if code != 200 || !strings.Contains(js, `"/api/claude/accounts/" + encodeURIComponent(name) + "/open"`) {
		t.Fatalf("app.js missing /open action")
	}

	// Missing browser error is surfaced cleanly through the default OpenAccount path.
	t.Setenv(browserprofile.EnvBrowser, filepath.Join(dir, "no-such-browser"))
	srvDefault, err := New(Options{
		Store:       agypool.Store{Root: filepath.Join(dir, "agy")},
		ClaudeStore: &store,
	}, 4319)
	if err != nil {
		t.Fatal(err)
	}
	code, body = srvDefault.testDo(t, "POST", "/api/claude/accounts/blue/open", "{}")
	if code != 409 || !strings.Contains(body, browserprofile.EnvBrowser) {
		t.Fatalf("missing browser: code=%d body=%s", code, body)
	}
}

func TestClaudeSplitControls(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", dir)
	t.Setenv("PEERAGENT_CLAUDE_POOL_DIR", filepath.Join(dir, "claude"))
	t.Setenv("PEERAGENT_STATE_DIR", filepath.Join(dir, "jobs"))
	store, err := claudepool.Open()
	if err != nil {
		t.Fatal(err)
	}
	srv, err := New(Options{Store: agypool.Store{Root: filepath.Join(dir, "agy")}, ClaudeStore: &store}, 4319)
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		path, body string
		code       int
	}{
		{"rebalance", `{"apply":true}`, 400},
		{"split", `{"enabled":true,"across":3,"top":-1}`, 400},
		{"split", `{"enabled":true,"across":3,"top":0}`, 200},
		{"split", `{"enabled":true,"across":4,"top":3}`, 400},
		{"split", `{"enabled":true,"across":0,"top":3}`, 400},
		{"split", `{"enabled":true,"across":3,"top":5}`, 200},
		{"rebalance", `{"apply":false}`, 200},
		{"rebalance", `{"apply":true}`, 200},
		{"split", `{"enabled":false,"across":3,"top":5}`, 200},
	} {
		if code, body := srv.testDo(t, "POST", "/api/claude/"+test.path, test.body); code != test.code {
			t.Fatalf("%s: %d %s", test.path, code, body)
		}
	}
	v, err := store.Snapshot(time.Now())
	if err != nil || v.Split.Enabled || v.Split.Top != 5 || v.Split.Across != 3 {
		t.Fatal(v.Split, err)
	}
}
