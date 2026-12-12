package claudepool

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/nklisch/peeragent/internal/accountpool"
)

const reply = `{"type":"control_response","response":{"request_id":"meter","subtype":"success","response":{"rate_limits_available":true,"rate_limits":{"five_hour":{"utilization":14,"resets_at":null},"seven_day":{"utilization":65},"seven_day_sonnet":{"utilization":null},"model_scoped":[{"display_name":"Fable","utilization":98,"resets_at":"2099-01-01T01:02:03Z"},{"display_name":"Sonnet","utilization":12}]}}}}`

func TestUsage(t *testing.T) {
	w, err := parseUsage(strings.NewReader(reply))
	if err != nil || len(w) != 4 || w[0].Fraction != 0.86 || !w[0].ResetAt.IsZero() || w[2].Window != "fable" || w[2].Fraction != 0.02 || w[2].ResetAt.Year() != 2099 {
		t.Fatalf("%v %v", w, err)
	}
	for _, bad := range []string{"{}", strings.Replace(reply, "true", "false", 1), strings.Replace(reply, "meter", "other", 1)} {
		if _, err := parseUsage(strings.NewReader(bad)); err == nil {
			t.Fatal("accepted missing reading")
		}
	}
}

func TestLoginAndProbeUseIsolatedClaudeCode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture")
	}
	dir := t.TempDir()
	t.Setenv("PEERAGENT_CLAUDE_POOL_DIR", dir)
	t.Setenv("ANTHROPIC_BASE_URL", "unused")
	t.Setenv("CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC", "1")
	t.Setenv("PATH", dir)
	script := `#!/bin/sh
set -eu
# macOS may resolve the temporary directory through /private.
test "$CLAUDE_CONFIG_DIR" -ef .
test -z "${ANTHROPIC_BASE_URL-}"
test -z "${CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC-}"
test "$DISABLE_TELEMETRY" = 1 && test "$DISABLE_ERROR_REPORTING" = 1
test "$DISABLE_AUTOUPDATER" = 1
case "$*" in
 "auth login --claudeai") exit 0;;
 *stream-json*) read -r line
 case "$line" in *get_usage*skip_behaviors*) echo '` + reply + `';; *) exit 1;; esac;;
 *) exit 1;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "claude"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	store, err := Open()
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Login(context.Background(), "blue", true); err != nil {
		t.Fatal(err)
	}
	if ok, err := store.Probe(context.Background(), "blue"); err != nil || ok {
		t.Fatal("probe not throttled")
	}
	v, err := store.Snapshot(time.Now())
	if err != nil || v.Routes[general] != "blue" || v.Routes["fable"] != "" {
		t.Fatalf("%+v %v", v, err)
	}
	if err := store.Limit("blue", "fable", 99); err != nil {
		t.Fatal(err)
	}
	v, _ = store.Snapshot(time.Now())
	if v.Routes["fable"] != "blue" {
		t.Fatal("limit update ignored")
	}
}

func TestFableSplitAndAffinity(t *testing.T) {
	now := time.Now()
	var cfg accountpool.Config
	var st accountpool.State
	for i, n := range []string{"a", "b", "c"} {
		cfg.Accounts = append(cfg.Accounts, accountpool.Account{Name: n, Enabled: true, Automatic: true})
		w := []accountpool.Window{{Window: "weekly", Fraction: .9, ResetAt: now.Add(time.Duration(i+1) * time.Hour)}, {Window: "fable", Fraction: []float64{.02, .6, .8}[i], ResetAt: now.Add(time.Duration(4-i) * time.Hour)}}
		st = accountpool.ApplyQuota(spec, st, n, accountpool.Readings{Groups: map[string]accountpool.GroupQuota{general: {Windows: w}}}, accountpool.QuotaFromProbe, now)
	}
	st.Accounts["a"].Groups[general].Quota.Windows[0].ResetAt = now.Add(24 * time.Hour)
	if v := snapshot(cfg, st, now); v.Routes[general] != "a" {
		t.Fatal("did not preserve Fable capacity", v.Routes)
	}
	st.Active[general] = "a"
	v := snapshot(cfg, st, now)
	if v.Routes["fable"] != "c" || v.Routes["opus"] != "a" || v.Routes[general] != "a" || v.Choose("fable", "", "a") != "a" {
		t.Fatal(v.Routes)
	}
	st.Active["fable"] = "b"
	if snapshot(cfg, st, now).Routes["fable"] != "b" {
		t.Fatal("lost sticky route")
	}
	cfg.Accounts[1].Enabled = false
	if snapshot(cfg, st, now).Routes["fable"] != "c" {
		t.Fatal("kept disabled account")
	}
	v = snapshot(cfg, st, now)
	for _, family := range []string{"opus", "fable"} {
		entries := v.spendOrder(family).Entries
		if len(entries) != 3 || entries[0].Name != v.Routes[family] || entries[2].Name != "b" || entries[2].Reason != "disabled" {
			t.Fatalf("wrong %s order: %v", family, entries)
		}
	}
	if snapshot(cfg, st, now.Add(time.Hour)).Routes["fable"] != "" {
		t.Fatal("routed on stale reading")
	}
}
