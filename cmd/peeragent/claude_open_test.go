package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/nklisch/peeragent/internal/accountpool"
	"github.com/nklisch/peeragent/internal/browserprofile"
	"github.com/nklisch/peeragent/internal/claudepool"
	"github.com/nklisch/peeragent/internal/input"
)

func TestClaudeOpenParse(t *testing.T) {
	req, err := input.Parse([]string{"claude-pool", "open", "alpha"}, nil, nil)
	if err != nil {
		t.Fatalf("parse open ACCOUNT: %v", err)
	}
	if req.Pool == nil || req.Pool.Provider != "claude" || req.Pool.Command != "open" || req.Pool.Name != "alpha" || req.Pool.WithResets {
		t.Fatalf("unexpected request: %+v", req.Pool)
	}

	req, err = input.Parse([]string{"claude-pool", "open", "--with-resets"}, nil, nil)
	if err != nil {
		t.Fatalf("parse open --with-resets: %v", err)
	}
	if req.Pool == nil || !req.Pool.WithResets || req.Pool.Name != "" {
		t.Fatalf("unexpected --with-resets request: %+v", req.Pool)
	}

	bad := [][]string{
		{"claude-pool", "open"},
		{"claude-pool", "open", "alpha", "--with-resets"},
		{"claude-pool", "open", "alpha", "beta"},
		{"claude-pool", "open", "user@example.test"},
		{"claude-pool", "open", "--port", "8080"},
	}
	for _, args := range bad {
		if _, err := input.Parse(args, nil, nil); err == nil {
			t.Fatalf("expected parse error for %q", args)
		}
	}
}

func setupClaudeOpenStore(t *testing.T) (claudepool.Store, time.Time) {
	t.Helper()
	t.Setenv("PEERAGENT_STATE_DIR", t.TempDir())
	t.Setenv("PEERAGENT_CLAUDE_POOL_DIR", t.TempDir())
	s, err := claudepool.Open()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	if err := s.Update(now, func(cfg *accountpool.Config, _ *accountpool.State) ([]accountpool.Event, error) {
		cfg.Accounts = []accountpool.Account{
			{Name: "triple-1", Enabled: true, Automatic: true},
			{Name: "triple-2", Enabled: true, Automatic: true},
			{Name: "triple-3", Enabled: true, Automatic: true},
			{Name: "urgent", Enabled: true, Automatic: true},
			{Name: "later", Enabled: true, Automatic: true},
		}
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}
	writeMeta := func(name, uuid, email string) {
		dir := s.ManagedAccountDir(name)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(map[string]any{
			"oauthAccount": map[string]string{
				"accountUuid":  uuid,
				"emailAddress": email,
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, ".claude.json"), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeMeta("triple-1", "uuid-triple", "triple@example.test")
	writeMeta("triple-2", "uuid-triple", "triple@example.test")
	writeMeta("triple-3", "uuid-triple", "triple@example.test")
	writeMeta("urgent", "uuid-urgent", "urgent@example.test")
	writeMeta("later", "uuid-later", "later@example.test")

	setQuota := func(name string, used float64, refill time.Duration) {
		if err := s.KeepReadings(name, accountpool.Readings{
			Groups: map[string]accountpool.GroupQuota{
				"claude": {Windows: []accountpool.Window{
					{ID: "weekly", Window: "weekly", Fraction: 1 - used/100, ResetAt: now.Add(refill)},
				}},
			},
		}, "probe", now); err != nil {
			t.Fatal(err)
		}
	}
	setQuota("triple-1", 95, 50*time.Hour)
	setQuota("triple-2", 95, 50*time.Hour)
	setQuota("triple-3", 95, 50*time.Hour)
	setQuota("urgent", 100, 90*time.Hour)
	setQuota("later", 40, 90*time.Hour)

	grant := claudepool.SavedReset{
		Label:     "Full reset",
		Left:      1,
		Clears:    []string{"seven_day"},
		ExpiresAt: now.Add(48 * time.Hour),
	}
	saved := map[string]claudepool.SavedResets{
		"triple-1": {ReadAt: now.Add(-time.Hour), Resets: []claudepool.SavedReset{grant}},
		"triple-2": {ReadAt: now, Resets: []claudepool.SavedReset{grant}},
		"triple-3": {ReadAt: now.Add(-2 * time.Hour), Resets: []claudepool.SavedReset{grant}},
		"urgent":   {ReadAt: now, Resets: []claudepool.SavedReset{grant}},
		"later":    {ReadAt: now, Resets: []claudepool.SavedReset{grant}},
	}
	raw, err := json.Marshal(saved)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.Path("saved-resets.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return s, now
}

func TestClaudeOpenWithResetsOrderTripleOnceAndControls(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake browser test runs on Unix")
	}
	s, _ := setupClaudeOpenStore(t)

	// 1) Closing each window advances in suggested order, opening the triple account once.
	dir := t.TempDir()
	logFile := filepath.Join(dir, "launches.log")
	fakeBin := filepath.Join(dir, "fake-browser")
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> " + logFile + "\n"
	if err := os.WriteFile(fakeBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	err := claudeOpen(context.Background(), strings.NewReader(""), &out, s, &input.PoolRequest{
		Provider:   "claude",
		Command:    "open",
		WithResets: true,
	}, claudepool.OpenOptions{Browser: fakeBin, URL: "http://127.0.0.1:18080/usage"})
	if err != nil {
		t.Fatalf("claudeOpen --with-resets: %v", err)
	}
	raw, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 3 {
		t.Fatalf("expected 3 browser launches (triple account counted once), got %d:\n%s", len(lines), string(raw))
	}
	if !strings.Contains(lines[0], "urgent@example.test") || !strings.Contains(lines[1], "triple@example.test") || !strings.Contains(lines[2], "later@example.test") {
		t.Fatalf("wrong launch order:\n%s", string(raw))
	}
	if !strings.Contains(out.String(), "Also listed as: triple-2, triple-3") {
		t.Fatalf("output missing duplicate note:\n%s", out.String())
	}

	// 2) Pressing Enter advances while a window is still open, and 'q' stops early.
	slowLog := filepath.Join(dir, "slow.log")
	pidLog := filepath.Join(dir, "slow.pids")
	slowBin := filepath.Join(dir, "slow-browser")
	slowScript := "#!/bin/sh\necho $$ >> " + pidLog + "\nprintf '%s\\n' \"$*\" >> " + slowLog + "\nsleep 5\n"
	if err := os.WriteFile(slowBin, []byte(slowScript), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if raw, err := os.ReadFile(pidLog); err == nil {
			for _, field := range strings.Fields(string(raw)) {
				var pid int
				if err := json.Unmarshal([]byte(field), &pid); err == nil && pid > 0 {
					if p, err := os.FindProcess(pid); err == nil {
						_ = p.Kill()
					}
				}
			}
		}
	})
	pr, pw := io.Pipe()
	var slowOut bytes.Buffer
	done := make(chan error, 1)
	go func() {
		done <- claudeOpen(context.Background(), pr, &slowOut, s, &input.PoolRequest{
			Provider:   "claude",
			Command:    "open",
			WithResets: true,
		}, claudepool.OpenOptions{Browser: slowBin, URL: "http://127.0.0.1:18080/usage"})
	}()
	// Wait briefly for first launch, press Enter for second, then 'q' to stop before third.
	waitForLines := func(want int) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			if data, err := os.ReadFile(slowLog); err == nil {
				got := strings.Split(strings.TrimSpace(string(data)), "\n")
				if len(got) >= want && got[0] != "" {
					return
				}
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for %d launches", want)
	}
	waitForLines(1)
	_, _ = io.WriteString(pw, "\n")
	waitForLines(2)
	_, _ = io.WriteString(pw, "q\n")
	_ = pw.Close()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("interactive stop: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("claudeOpen did not stop after q")
	}
	slowRaw, err := os.ReadFile(slowLog)
	if err != nil {
		t.Fatal(err)
	}
	slowLines := strings.Split(strings.TrimSpace(string(slowRaw)), "\n")
	if len(slowLines) != 2 {
		t.Fatalf("expected 2 launches before stopping with q, got %d:\n%s", len(slowLines), string(slowRaw))
	}
	if !strings.Contains(slowOut.String(), "Stopped after 2 of 3") {
		t.Fatalf("missing stop summary:\n%s", slowOut.String())
	}
}

func TestClaudeOpenMissingBrowserReported(t *testing.T) {
	s, _ := setupClaudeOpenStore(t)
	t.Setenv(browserprofile.EnvBrowser, filepath.Join(t.TempDir(), "missing-chrome"))
	var out bytes.Buffer
	err := claudeOpen(context.Background(), strings.NewReader(""), &out, s, &input.PoolRequest{
		Provider: "claude",
		Command:  "open",
		Name:     "urgent",
	}, claudepool.OpenOptions{})
	if err == nil || !strings.Contains(err.Error(), browserprofile.EnvBrowser) {
		t.Fatalf("expected missing browser error, got %v", err)
	}
}
