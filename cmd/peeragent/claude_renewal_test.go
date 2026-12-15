package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nklisch/peeragent/internal/claudepool"
	"github.com/nklisch/peeragent/internal/input"
)

func TestClaudeRenewalCommandParse(t *testing.T) {
	good := [][]string{
		{"claude-pool", "renewal"},
		{"claude-pool", "renewal", "list"},
		{"claude-pool", "renewal", "list", "--json"},
		{"claude-pool", "renewal", "list", "--text"},
		{"claude-pool", "renewal", "set", "slot-a", "2027-01-31", "--renews", "--monthly"},
		{"claude-pool", "renewal", "set", "--ends", "slot-b", "2027-02-15"},
		{"claude-pool", "renewal", "set", "slot-c", "2028-02-29", "--renews", "--annual"},
		{"claude-pool", "renewal", "set", "slot-d", "2027-03-01", "--renews", "--unknown"},
		{"claude-pool", "renewal", "remove", "slot-a"},
	}
	for _, args := range good {
		req, err := input.Parse(args, nil, nil)
		if err != nil || req.Pool == nil || req.Pool.Provider != "claude" || req.Pool.Command != "renewal" {
			t.Fatalf("Parse(%v) = %+v, %v", args, req, err)
		}
	}

	bad := [][]string{
		{"claude-pool", "renewal", "bogus"},
		{"claude-pool", "renewal", "set", "slot-a"},
		{"claude-pool", "renewal", "set", "slot-a", "2027-01-31"},
		{"claude-pool", "renewal", "set", "slot-a", "2027-01-31", "--renews", "--ends"},
		{"claude-pool", "renewal", "set", "slot-a", "2027-01-31", "--renews", "--monthly", "--annual"},
		{"claude-pool", "renewal", "set", "slot-a", "2027-02-30", "--renews"},
		{"claude-pool", "renewal", "set", "user@example.org", "2027-01-31", "--renews"},
		{"claude-pool", "renewal", "set", "slot-a", "2027-01-31", "--renews", "--weekly"},
		{"claude-pool", "renewal", "remove"},
		{"claude-pool", "renewal", "remove", "a@example.org"},
		{"claude-pool", "renewal", "list", "extra"},
	}
	for _, args := range bad {
		if req, err := input.Parse(args, nil, nil); err == nil {
			t.Fatalf("Parse(%v) succeeded unexpectedly: %+v", args, req)
		}
	}
}

func TestClaudeRenewalCommandLifecycle(t *testing.T) {
	root := t.TempDir()
	t.Setenv("PEERAGENT_CLAUDE_POOL_DIR", root)
	store, err := claudepool.Open()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, time.December, 15, 11, 0, 0, 0, time.Local)

	runCmd := func(args ...string) (string, error) {
		t.Helper()
		req, err := input.Parse(append([]string{"claude-pool", "renewal"}, args...), nil, nil)
		if err != nil {
			return "", err
		}
		var out bytes.Buffer
		err = claudeRenewalCommand(&out, store, req.Pool, now)
		return out.String(), err
	}

	// Empty list works cleanly.
	out, err := runCmd("list")
	if err != nil || !strings.Contains(out, "No Claude renewal dates recorded") {
		t.Fatalf("empty list: %q, %v", out, err)
	}
	jsonOut, err := runCmd("list", "--json")
	if err != nil || strings.TrimSpace(jsonOut) != "[]" {
		t.Fatalf("empty json list: %q, %v", jsonOut, err)
	}

	// Set three entries: upcoming, estimated (rolled forward), and passed ends (check billing).
	if out, err = runCmd("set", "slot-a", "2027-01-31", "--renews", "--monthly"); err != nil || !strings.Contains(out, "Saved slot-a: renews 2027-01-31 (monthly, checked 2026-12-15)") {
		t.Fatalf("set slot-a: %q, %v", out, err)
	}
	if _, err = runCmd("set", "slot-b", "2026-11-30", "--renews", "--monthly"); err != nil {
		t.Fatalf("set slot-b: %v", err)
	}
	if _, err = runCmd("set", "slot-c", "2026-12-10", "--ends"); err != nil {
		t.Fatalf("set slot-c: %v", err)
	}

	// Verify file permissions and content beside the pool store.
	info, err := os.Stat(filepath.Join(root, "renewals.json"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm()&0o077 != 0 {
		t.Fatalf("renewals.json permissions too open: %v", info.Mode().Perm())
	}

	// Text list orders check-billing first, then soonest upcoming.
	textOut, err := runCmd("list")
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(textOut), "\n")
	if len(lines) != 3 {
		t.Fatalf("want 3 lines, got:\n%s", textOut)
	}
	if !strings.HasPrefix(lines[0], "slot-c") || !strings.Contains(lines[0], "Check billing") {
		t.Fatalf("line 0 = %q", lines[0])
	}
	if !strings.HasPrefix(lines[1], "slot-b") || !strings.Contains(lines[1], "Renews Dec 30 · 15 days") || !strings.Contains(lines[1], "estimated") {
		t.Fatalf("line 1 = %q", lines[1])
	}
	if !strings.HasPrefix(lines[2], "slot-a") || !strings.Contains(lines[2], "Renews Jan 31 · 47 days") {
		t.Fatalf("line 2 = %q", lines[2])
	}

	// JSON list returns evaluated entries in sorted order.
	jsonOut, err = runCmd("list", "--json")
	if err != nil {
		t.Fatal(err)
	}
	var rows []claudepool.RenewalView
	if err := json.Unmarshal([]byte(jsonOut), &rows); err != nil || len(rows) != 3 {
		t.Fatalf("json list: %v, %s", err, jsonOut)
	}
	if rows[0].Label != "slot-c" || !rows[0].CheckBilling || rows[1].Label != "slot-b" || !rows[1].Estimated || rows[2].Label != "slot-a" || rows[2].DaysUntil != 47 {
		t.Fatalf("unexpected rows: %+v", rows)
	}

	// Remove one entry; removing again fails clearly.
	if out, err = runCmd("remove", "slot-b"); err != nil || !strings.Contains(out, "Removed renewal date for slot-b") {
		t.Fatalf("remove slot-b: %q, %v", out, err)
	}
	if _, err = runCmd("remove", "slot-b"); err == nil {
		t.Fatal("second remove succeeded unexpectedly")
	}

	// Verify claude-pool status --json does not expose private renewals.
	var statusBuf bytes.Buffer
	if err := claudeStatus(&statusBuf, store, true); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(statusBuf.String(), "2027-01-31") || strings.Contains(statusBuf.String(), "renewals") {
		t.Fatalf("claude-pool status leaked renewals: %s", statusBuf.String())
	}
}
