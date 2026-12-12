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
	if a.Name != "blue" || v.Routes["fable"] != "blue" || a.Limits["5h"] != 100 || a.Limits["weekly"] != 100 || a.Groups[0].Quota.Windows[1].Fraction != .14 || v.Accounts[1].Groups[0].Quota != nil {
		t.Fatal(v)
	}
	if code, _ := srv.testDo(t, "POST", "/api/claude/accounts/blue/limit", `{"window":"fable","limit":86}`); code != 200 {
		t.Fatal(code)
	}
	if v = get(); v.Routes["fable"] != "" || v.Routes["claude"] != "blue" {
		t.Fatal(v.Routes)
	}
}
