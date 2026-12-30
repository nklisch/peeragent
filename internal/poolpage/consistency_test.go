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
	"github.com/nklisch/peeragent/internal/codexpool"
	"github.com/nklisch/peeragent/internal/gemini"
)

func TestPoolPageUnifiedStatesAndOrdering(t *testing.T) {
	root := t.TempDir()
	t.Setenv("PEERAGENT_STATE_DIR", filepath.Join(root, "jobs"))
	t.Setenv("PEERAGENT_CLAUDE_POOL_DIR", filepath.Join(root, "claude"))

	loc := time.Local
	now := time.Date(2026, 12, 30, 13, 5, 0, 0, loc).UTC()
	jan2 := time.Date(2027, 1, 2, 3, 2, 0, 0, loc).UTC()
	jan5 := time.Date(2027, 1, 5, 18, 38, 0, 0, loc).UTC()
	dec27 := time.Date(2026, 12, 27, 12, 0, 0, 0, loc).UTC()
	dec28 := time.Date(2026, 12, 28, 14, 0, 0, 0, loc).UTC()
	dec30End := time.Date(2026, 12, 30, 16, 6, 0, 0, loc).UTC()
	sunReset := time.Date(2027, 1, 3, 14, 3, 0, 0, loc).UTC()

	stop100 := 100
	fullLimit := &accountpool.Thresholds{Stop5h: &stop100, StopWeekly: &stop100}

	agyStore := agypool.New(filepath.Join(root, "agy"))
	if err := agyStore.Update(now, func(cfg *agypool.Config, st *agypool.State) ([]agypool.Event, error) {
		cfg.Accounts = []agypool.Account{
			{Name: "cobalt", Email: "cobalt@example.test", Priority: 0, Enabled: true, Automatic: true, Thresholds: fullLimit},
			{Name: "amber", Email: "amber@example.test", Priority: 1, Enabled: true, Automatic: true, Thresholds: fullLimit},
			{Name: "dusk", Email: "dusk@example.test", Priority: 2, Enabled: true, Automatic: true, Thresholds: fullLimit},
			{Name: "cedar", Email: "cedar@example.test", Priority: 3, Enabled: true, Automatic: true, Thresholds: fullLimit},
			{Name: "frost", Email: "frost@example.test", Priority: 4, Enabled: true, Automatic: true, Thresholds: fullLimit},
		}
		*st = agypool.ApplyQuota(*st, "cobalt", agypool.Readings{
			At: now.Add(-4 * time.Minute),
			Groups: map[string]agypool.GroupQuota{
				gemini.QuotaGroupGemini: {Windows: []agypool.Window{
					{ID: "gemini-weekly", Window: "weekly", Fraction: 0.55, ResetAt: jan5},
				}},
			},
		}, agypool.QuotaFromProbe, now.Add(-4*time.Minute))
		*st = agypool.ApplyQuota(*st, "amber", agypool.Readings{
			At: now.Add(-time.Minute),
			Groups: map[string]agypool.GroupQuota{
				gemini.QuotaGroupGemini: {Windows: []agypool.Window{
					{ID: "gemini-weekly", Window: "weekly", Fraction: 1.0, ResetAt: jan2},
					{ID: "gemini-5h", Window: "5h", Fraction: 0.99, ResetAt: now.Add(4*time.Hour + 55*time.Minute)},
				}},
			},
		}, agypool.QuotaFromProbe, now.Add(-time.Minute))
		*st, _ = accountpool.Observe(agypool.Spec, *st, "dusk", "gemini-4-neon", accountpool.Outcome{
			Kind:       accountpool.KindQuota,
			Message:    "Individual quota reached",
			ResetsAt:   dec30End,
			ResetFrom:  accountpool.ResetFromStop,
			QuotaGroup: gemini.QuotaGroupGemini,
		}, "job-held", dec27)
		*st = agypool.ApplyQuota(*st, "dusk", agypool.Readings{
			At: dec28,
			Groups: map[string]agypool.GroupQuota{
				gemini.QuotaGroupGemini: {Windows: []agypool.Window{
					{ID: "gemini-weekly", Window: "weekly", Fraction: 1.0, ResetAt: dec30End},
					{ID: "gemini-5h", Window: "5h", Fraction: 0.99, ResetAt: now.Add(4*time.Hour + 6*time.Minute)},
				}},
			},
		}, agypool.QuotaFromProbe, dec28)
		*st = agypool.ApplyQuota(*st, "cedar", agypool.Readings{
			At: now.Add(-8 * time.Minute),
			Groups: map[string]agypool.GroupQuota{
				gemini.QuotaGroupGemini: {Windows: []agypool.Window{
					{ID: "gemini-weekly", Window: "weekly", Fraction: 0, ResetAt: sunReset},
					{ID: "gemini-5h", Window: "5h", Fraction: 1.0, ResetAt: now.Add(5 * time.Hour)},
				}},
			},
		}, agypool.QuotaFromProbe, now.Add(-8*time.Minute))
		*st, _ = accountpool.Observe(agypool.Spec, *st, "frost", "gemini-4-neon", accountpool.Outcome{
			Kind:    accountpool.KindSignIn,
			Message: "Authentication required",
		}, "", now.Add(-time.Hour))
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}

	codexStore := codexpool.New(filepath.Join(root, "codex"))
	if err := codexStore.Update(now, func(cfg *codexpool.Config, st *codexpool.State) ([]codexpool.Event, error) {
		cfg.Accounts = []codexpool.Account{
			{Name: "maple", Email: "maple@example.test", Priority: 0, Enabled: true, Automatic: true},
			{Name: "birch", Email: "birch@example.test", Priority: 1, Enabled: true, Automatic: true},
		}
		*st = codexpool.ApplyQuota(*st, "maple", codexpool.Readings{
			At: now.Add(-2 * time.Minute),
			Groups: map[string]codexpool.GroupQuota{
				codexpool.QuotaGroupCodex: {Windows: []codexpool.Window{
					{ID: "codex-weekly", Window: "weekly", Fraction: 0.82, ResetAt: jan2},
				}},
			},
		}, codexpool.QuotaFromProbe, now.Add(-2*time.Minute))
		*st = codexpool.ApplyQuota(*st, "birch", codexpool.Readings{
			At: now.Add(-2 * time.Minute),
			Groups: map[string]codexpool.GroupQuota{
				codexpool.QuotaGroupCodex: {Windows: []codexpool.Window{
					{ID: "codex-weekly", Window: "weekly", Fraction: 1.0, ResetAt: now.Add(-2*time.Minute + accountpool.WeekLength)},
				}},
			},
		}, codexpool.QuotaFromProbe, now.Add(-2*time.Minute))
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}

	claudeStore, err := claudepool.Open()
	if err != nil {
		t.Fatal(err)
	}
	if err := claudeStore.Update(now, func(cfg *accountpool.Config, st *accountpool.State) ([]accountpool.Event, error) {
		cfg.Accounts = []accountpool.Account{
			{Name: "pine", Priority: 0, Enabled: true, Automatic: true},
			{Name: "oak", Priority: 1, Enabled: true, Automatic: true},
		}
		st.Accounts = map[string]accountpool.AccountState{
			"pine": {QuotaProbedAt: now},
			"oak":  {NeedsSignIn: now.Add(-time.Hour)},
		}
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := claudeStore.KeepReadings("pine", accountpool.Readings{
		At: now.Add(-time.Minute),
		Groups: map[string]accountpool.GroupQuota{
			"claude": {Windows: []accountpool.Window{
				{ID: "weekly", Window: "weekly", Fraction: 0.66, ResetAt: jan2},
				{ID: "fable", Window: "fable", Fraction: 0.92, ResetAt: jan2},
			}},
		},
	}, accountpool.QuotaFromProbe, now.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"pine", "oak"} {
		home := claudeStore.ManagedAccountDir(name)
		if err := os.MkdirAll(home, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(home, ".claude.json"), []byte(`{"oauthAccount":{"emailAddress":"`+name+`@example.test"}}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	srv, err := New(Options{
		Store:       agyStore,
		CodexStore:  &codexStore,
		ClaudeStore: &claudeStore,
		Now:         func() time.Time { return now },
	}, testPort)
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.refresh(); err != nil {
		t.Fatal(err)
	}

	code, body := srv.testDo(t, "GET", "/api/pool", "")
	if code != 200 {
		t.Fatalf("GET /api/pool: %d %s", code, body)
	}
	var pv PoolView
	if err := json.Unmarshal([]byte(body), &pv); err != nil {
		t.Fatal(err)
	}
	entries := pv.Orders[0].Entries
	if len(entries) != 5 {
		t.Fatalf("gemini order entries: %+v", entries)
	}
	if entries[0].Name != "amber" || entries[0].Reason != "next job goes here" {
		t.Fatalf("rank 1: %+v", entries[0])
	}
	if entries[1].Name != "cobalt" || entries[1].Reason != "then this one" {
		t.Fatalf("rank 2: %+v", entries[1])
	}
	if entries[2].Name != "dusk" || entries[2].State != "held" || entries[2].Reason != "refused on Dec 27, readings say free since Dec 28, trying again" {
		t.Fatalf("rank 3: %+v", entries[2])
	}
	if entries[3].Name != "cedar" || entries[3].State != "spent" {
		t.Fatalf("rank 4: %+v", entries[3])
	}
	if entries[4].Name != "frost" || entries[4].State != "needs_sign_in" {
		t.Fatalf("rank 5: %+v", entries[4])
	}
	if pv.Codex.Orders[0].Entries[0].Name != "maple" || pv.Codex.Orders[0].Entries[0].Reason != "next job goes here" {
		t.Fatalf("codex rank 1: %+v", pv.Codex.Orders[0].Entries)
	}
	if pv.Claude.Orders[0].Entries[0].Name != "pine" || pv.Claude.Orders[0].Entries[0].Reason != "next job goes here" {
		t.Fatalf("claude rank 1: %+v", pv.Claude.Orders[0].Entries)
	}
	// Check app.js has canonical ordering, not started wording, and held state.
	_, js := srv.testDo(t, "GET", "/app.js", "")
	for _, want := range []string{`held: ["held", "warn"]`, `"Not started"`, `formatPlaceReason`, `running now`} {
		if !strings.Contains(js, want) {
			t.Fatalf("app.js missing %q", want)
		}
	}
}
