package codexpool

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/nklisch/peeragent/internal/accountpool"
)

func TestMain(m *testing.M) {
	if strings.TrimSuffix(filepath.Base(os.Args[0]), ".exe") == "codex" {
		fakeCodexMain()
		return
	}
	Notifier = nil
	os.Exit(m.Run())
}

// fakeCodexMain is a stand-in `codex` binary that records its arguments and
// CODEX_HOME, handles `login`, `login status`, and `app-server --listen stdio://`
// (account/read, account/rateLimits/read, account/rateLimitResetCredit/consume).
func fakeCodexMain() {
	recordPath := os.Getenv("FAKE_CODEX_RECORD")
	if recordPath != "" {
		rec := map[string]any{
			"args":       os.Args[1:],
			"codex_home": os.Getenv("CODEX_HOME"),
		}
		line, _ := json.Marshal(rec)
		f, err := os.OpenFile(recordPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err == nil {
			_, _ = f.Write(append(line, '\n'))
			_ = f.Close()
		}
	}
	if len(os.Args) < 2 {
		os.Exit(2)
	}
	switch os.Args[1] {
	case "login":
		if len(os.Args) >= 3 && os.Args[2] == "status" {
			if _, err := os.Stat(filepath.Join(os.Getenv("CODEX_HOME"), "auth.json")); err == nil {
				_, _ = os.Stdout.WriteString("Logged in using ChatGPT\n")
				os.Exit(0)
			}
			_, _ = os.Stdout.WriteString("Not logged in\n")
			os.Exit(1)
		}
		// Simulate `codex login` writing auth.json inside CODEX_HOME.
		home := os.Getenv("CODEX_HOME")
		if home != "" {
			_ = os.MkdirAll(home, 0o700)
			_ = os.WriteFile(filepath.Join(home, "auth.json"), []byte(`{"fake":"ok"}`+"\n"), 0o600)
		}
		_, _ = os.Stdout.WriteString("Visit https://auth.openai.com/codex/device and enter code ABCD-1234\n")
		os.Exit(0)
	case "app-server":
		fakeAppServer()
	default:
		os.Exit(0)
	}
}

func fakeAppServer() {
	home := os.Getenv("CODEX_HOME")
	email := os.Getenv("FAKE_CODEX_EMAIL")
	if email == "" {
		email = filepath.Base(home) + "@example.com"
	}
	used5h := 20.0
	used7d := 17.0
	resets := 2
	if data, err := os.ReadFile(filepath.Join(home, "fake-reset-consumed")); err == nil && len(data) > 0 {
		used5h = 0
		used7d = 0
		resets = 1
	}
	reset5h := time.Now().UTC().Add(3 * time.Hour).Unix()
	reset7d := time.Now().UTC().Add(5 * 24 * time.Hour).Unix()
	exp := time.Now().UTC().Add(48 * time.Hour).Unix()

	dec := json.NewDecoder(os.Stdin)
	enc := json.NewEncoder(os.Stdout)
	for {
		var req struct {
			ID     *int           `json:"id"`
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		if err := dec.Decode(&req); err != nil {
			os.Exit(0)
		}
		if req.ID == nil {
			continue
		}
		switch req.Method {
		case "initialize":
			_ = enc.Encode(map[string]any{"id": *req.ID, "result": map[string]any{"codexHome": home}})
		case "account/read":
			_ = enc.Encode(map[string]any{
				"id": *req.ID,
				"result": map[string]any{
					"account": map[string]any{
						"type":     "chatgpt",
						"email":    email,
						"planType": "pro",
					},
					"requiresOpenaiAuth": true,
				},
			})
		case "account/rateLimits/read":
			_ = enc.Encode(map[string]any{
				"id": *req.ID,
				"result": map[string]any{
					"ordinaryUsageAllowed": true,
					"rateLimits": map[string]any{
						"limitId": "codex",
						"primary": map[string]any{
							"usedPercent":        used5h,
							"windowDurationMins": 300,
							"resetsAt":           reset5h,
						},
						"secondary": map[string]any{
							"usedPercent":        used7d,
							"windowDurationMins": 10080,
							"resetsAt":           reset7d,
						},
						"credits": map[string]any{
							"hasCredits": true,
							"unlimited":  false,
							"balance":    "120.5000",
						},
						"planType": "pro",
					},
					"rateLimitResetCredits": map[string]any{
						"availableCount": resets,
						"credits": []map[string]any{
							{
								"id":          "rc_1",
								"resetType":   "codexRateLimits",
								"status":      "available",
								"grantedAt":   time.Now().UTC().Add(-24 * time.Hour).Unix(),
								"expiresAt":   exp,
								"title":       "Full reset",
								"description": "Free reset credit",
							},
						},
					},
				},
			})
		case "account/rateLimitResetCredit/consume":
			_ = os.WriteFile(filepath.Join(home, "fake-reset-consumed"), []byte("1"), 0o600)
			_ = enc.Encode(map[string]any{
				"id":     *req.ID,
				"result": map[string]any{"outcome": "reset"},
			})
		default:
			_ = enc.Encode(map[string]any{"id": *req.ID, "error": map[string]any{"code": -32601, "message": "unknown method"}})
		}
	}
}

func installFakeCodex(t *testing.T) (binDir, recordPath string) {
	t.Helper()
	dir := t.TempDir()
	binDir = filepath.Join(dir, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	name := "codex"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	bin, err := os.ReadFile(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(binDir, name), bin, 0o755); err != nil {
		t.Fatal(err)
	}
	recordPath = filepath.Join(dir, "calls.jsonl")
	t.Setenv("FAKE_CODEX_RECORD", recordPath)
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CODEX_HOME", filepath.Join(dir, "empty-default-home"))
	t.Setenv("PEERAGENT_STATE_DIR", filepath.Join(dir, "state"))
	return binDir, recordPath
}

func readCalls(t *testing.T, recordPath string) []struct {
	Args      []string `json:"args"`
	CodexHome string   `json:"codex_home"`
} {
	t.Helper()
	data, err := os.ReadFile(recordPath)
	if err != nil {
		t.Fatal(err)
	}
	var out []struct {
		Args      []string `json:"args"`
		CodexHome string   `json:"codex_home"`
	}
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if line == "" {
			continue
		}
		var rec struct {
			Args      []string `json:"args"`
			CodexHome string   `json:"codex_home"`
		}
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatal(err)
		}
		out = append(out, rec)
	}
	return out
}

func TestAddCreatesHomeAndRunsCodexLogin(t *testing.T) {
	_, record := installFakeCodex(t)
	store := Store{Root: t.TempDir()}

	var out bytes.Buffer
	res, err := store.Add(context.Background(), SignInIO{Output: &out}, AddOptions{Name: "work"})
	if err != nil {
		t.Fatalf("Add: %v", err)
	}
	if res.Name != "work" || res.Outcome.Kind != accountpool.KindSuccess {
		t.Fatalf("unexpected result: %+v", res)
	}
	// Verify account home was created and renamed to accounts/work.
	acctDir := store.ManagedAccountDir("work")
	info, err := os.Stat(acctDir)
	if err != nil || !info.IsDir() {
		t.Fatalf("account home missing: %v", err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o700 {
		t.Fatalf("account home perm = %o, want 0700", info.Mode().Perm())
	}
	// Verify stand-in codex binary received `login` with CODEX_HOME inside pool.
	calls := readCalls(t, record)
	if len(calls) < 2 {
		t.Fatalf("expected login + app-server calls, got %+v", calls)
	}
	if strings.Join(calls[0].Args, " ") != "login" {
		t.Fatalf("first call args = %v, want [login]", calls[0].Args)
	}
	if !strings.HasPrefix(calls[0].CodexHome, filepath.Join(store.Root, "accounts")) {
		t.Fatalf("login CODEX_HOME = %q, want under %s", calls[0].CodexHome, store.Root)
	}
	// Verify usage and reset options were read and persisted.
	status, err := store.Snapshot(time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	if len(status.Accounts) != 1 || status.Accounts[0].Name != "work" {
		t.Fatalf("status accounts: %+v", status.Accounts)
	}
	acc := status.Accounts[0]
	if acc.Groups[0].Quota == nil || len(acc.Groups[0].Quota.Windows) != 2 {
		t.Fatalf("expected weekly + 5h windows, got %+v", acc.Groups[0].Quota)
	}
	if acc.ResetOptions == nil || acc.ResetOptions.AvailableResets != 2 || acc.ResetOptions.PlanType != "pro" {
		t.Fatalf("expected reset options, got %+v", acc.ResetOptions)
	}
}

func TestAdoptExistingSingleSignInAndPreserveOnRemove(t *testing.T) {
	installFakeCodex(t)
	existing := t.TempDir()
	authPath := filepath.Join(existing, "auth.json")
	if err := os.WriteFile(authPath, []byte(`{"token":"untouched"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CODEX_HOME", existing)

	store := Store{Root: t.TempDir()}
	adopted, err := store.EnsureAdopted()
	if err != nil || !adopted {
		t.Fatalf("EnsureAdopted = (%v, %v), want (true, nil)", adopted, err)
	}
	cfg, _, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Accounts) != 1 || cfg.Accounts[0].Name != DefaultAccountName || cfg.Accounts[0].Home != existing || cfg.Accounts[0].Priority != 0 {
		t.Fatalf("adopted config = %+v", cfg.Accounts)
	}
	if got := store.AccountDir(DefaultAccountName); got != existing {
		t.Fatalf("AccountDir(default) = %q, want %q", got, existing)
	}
	// Removing the adopted account must remove it from pool.json without
	// deleting ~/.codex, and EnsureAdopted must not re-adopt it afterward.
	external, err := store.Remove(DefaultAccountName)
	if err != nil || !external {
		t.Fatalf("Remove(default) = (%v, %v), want (true, nil)", external, err)
	}
	if _, err := os.Stat(authPath); err != nil {
		t.Fatalf("Remove deleted external auth.json: %v", err)
	}
	reAdopted, err := store.EnsureAdopted()
	if err != nil || reAdopted {
		t.Fatalf("EnsureAdopted after explicit remove = (%v, %v), want (false, nil)", reAdopted, err)
	}
}

func TestClaimResetOnlyOnExplicitCall(t *testing.T) {
	_, record := installFakeCodex(t)
	store := Store{Root: t.TempDir()}
	if _, err := store.Add(context.Background(), SignInIO{}, AddOptions{Name: "a"}); err != nil {
		t.Fatal(err)
	}
	// Hold account a as spent, then claim a reset explicitly.
	now := time.Now().UTC()
	if err := store.Update(now, func(_ *Config, st *State) ([]Event, error) {
		*st, _ = Observe(*st, "a", "gpt-6-luna", Outcome{
			Kind:       accountpool.KindQuota,
			QuotaGroup: QuotaGroupCodex,
			ResetsAt:   now.Add(2 * time.Hour),
			ResetFrom:  accountpool.ResetFromStop,
			Message:    "You've hit your usage limit.",
		}, "job-1", now)
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}
	msg, err := store.ClaimReset(context.Background(), "a", "")
	if err != nil || !strings.Contains(msg, "Claimed a usage reset credit on a") {
		t.Fatalf("ClaimReset: msg=%q err=%v", msg, err)
	}
	status, err := store.Snapshot(time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	if status.Accounts[0].Groups[0].State != "ready" {
		t.Fatalf("expected a ready after ClaimReset, got %+v", status.Accounts[0].Groups[0])
	}
	if status.Accounts[0].ResetOptions == nil || status.Accounts[0].ResetOptions.AvailableResets != 1 {
		t.Fatalf("expected remaining reset credits decremented to 1, got %+v", status.Accounts[0].ResetOptions)
	}
	_ = record
}

func TestPerAccountStopAndReserveThresholds(t *testing.T) {
	t0 := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	intPtr := func(v int) *int { return &v }
	cfg := Config{
		Accounts: []Account{
			{Name: "a", Priority: 0, Enabled: true, Automatic: true},
			{Name: "b", Priority: 1, Enabled: true, Automatic: true},
		},
	}
	// Both accounts have active weekly windows (a resets sooner), a has 15%
	// weekly left (85% used), b has 80% weekly left (20% used).
	st := State{Active: map[string]string{QuotaGroupCodex: "a"}}
	st = ApplyQuota(st, "a", Readings{
		Groups: map[string]GroupQuota{QuotaGroupCodex: {Windows: []Window{
			{ID: "codex-weekly", Window: "weekly", Fraction: 0.15, ResetAt: t0.Add(24 * time.Hour)},
			{ID: "codex-5h", Window: "5h", Fraction: 0.50, ResetAt: t0.Add(3 * time.Hour)},
		}}},
		At: t0,
	}, QuotaFromProbe, t0)
	st = ApplyQuota(st, "b", Readings{
		Groups: map[string]GroupQuota{QuotaGroupCodex: {Windows: []Window{
			{ID: "codex-weekly", Window: "weekly", Fraction: 0.80, ResetAt: t0.Add(72 * time.Hour)},
			{ID: "codex-5h", Window: "5h", Fraction: 0.90, ResetAt: t0.Add(4 * time.Hour)},
		}}},
		At: t0,
	}, QuotaFromProbe, t0)

	// Default rules: weekly drains to 0% before handing on, so a stays active.
	if d := Choose(cfg, st, Request{Model: "gpt-6-luna"}, t0.Add(time.Minute)); d.Account != "a" {
		t.Fatalf("default weekly drain chose %q, want a", d.Account)
	}

	// Lowering a's weekly stop threshold to 80% (used 85% >= 80%) hands on to b!
	cfg.Accounts[0].Thresholds = &Thresholds{StopWeekly: intPtr(80)}
	if d := Choose(cfg, st, Request{Model: "gpt-6-luna"}, t0.Add(time.Minute)); d.Account != "b" || d.Reason != ReasonNext {
		t.Fatalf("stop_weekly=80 chose %+v, want next->b", d)
	}

	// Raising a's weekly reserve to 20% (15% left <= 20% reserve) holds a even
	// when b is also unavailable (e.g. disabled), keeping the 20% reserve safe!
	cfg.Accounts[0].Thresholds = &Thresholds{ReserveWeekly: intPtr(20)}
	cfg.Accounts[1].Enabled = false
	d := Choose(cfg, st, Request{Model: "gpt-6-luna"}, t0.Add(time.Minute))
	if d.Refusal == nil || d.Refusal.Kind != accountpool.KindQuota || !strings.Contains(d.Refusal.Message, "20% reserve") {
		t.Fatalf("reserve_weekly=20 expected refusal mentioning 20%% reserve, got %+v", d)
	}
	// Pinned --account a can still run while provider quota > 0.
	if pinned := Choose(cfg, st, Request{Model: "gpt-6-luna", Only: "a"}, t0.Add(time.Minute)); pinned.Account != "a" {
		t.Fatalf("pinned a with reserve should still run, got %+v", pinned)
	}
}

func TestParseRateLimitsProLiteWeeklyOnlyAndTwoWindow(t *testing.T) {
	now := time.Date(2026, 12, 11, 20, 0, 0, 0, time.UTC)
	prolite := `{
		"ordinaryUsageAllowed": true,
		"rateLimits": {
			"limitId": "codex",
			"primary": {"usedPercent": 17, "windowDurationMins": 10080, "resetsAt": 1797614780},
			"secondary": null,
			"credits": {"hasCredits": true, "unlimited": false, "balance": "4766.0746615000"},
			"planType": "prolite"
		},
		"rateLimitResetCredits": {
			"availableCount": 2,
			"credits": [{"id": "c1", "status": "available", "grantedAt": 1794523156, "expiresAt": 1797115156, "title": "Full reset"}]
		}
	}`
	r, err := ParseRateLimitsResponse([]byte(prolite), now)
	if err != nil {
		t.Fatal(err)
	}
	wins := r.Groups[QuotaGroupCodex].Windows
	if len(wins) != 1 || wins[0].Window != "weekly" || wins[0].Fraction < 0.829 || wins[0].Fraction > 0.831 {
		t.Fatalf("prolite windows = %+v, want 1 weekly at ~0.83", wins)
	}
	if r.ResetOptions == nil || r.ResetOptions.AvailableResets != 2 || r.ResetOptions.Credits == nil || r.ResetOptions.Credits.Balance != "4766.0746615000" {
		t.Fatalf("prolite reset options = %+v", r.ResetOptions)
	}
}
