package claudepool

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Finding 4: Simultaneous Refresh on one account and token renewal on another
// proceed independently, same-account Refresh reports busy promptly, and local
// contention never records a provider cooldown.
func TestRefreshAndRenewalOnDifferentAccountsDoNotBlock(t *testing.T) {
	f := scratch(t, "blue", "green")
	f.ready(t)
	t.Setenv("PATH", f.home+string(os.PathListSeparator)+"/usr/bin"+string(os.PathListSeparator)+"/bin")
	// Expire green's access token so a pinned turn on green must run native renewal.
	greenDir := f.ManagedAccountDir("green")
	expired := savedLogin{"expired-green", "refresh-p1", 1}
	must(t, writeRecord(filepath.Join(greenDir, credentials), expired.native("max")))

	gate := filepath.Join(f.home, "blue-gate")
	entered := filepath.Join(f.home, "blue-entered")
	must(t, os.WriteFile(gate, []byte("1"), 0o600))

	blueDir := f.ManagedAccountDir("blue")
	script := fmt.Sprintf(`#!/bin/sh
set -eu
read -r line
if [ "$CLAUDE_CONFIG_DIR" = %q ]; then
  echo 1 > %q
  while [ -f %q ]; do sleep 0.02; done
else
  echo '{"claudeAiOauth":{"accessToken":"renewed-green","refreshToken":"rotated-green","expiresAt":4102444800000}}' > .credentials.json
fi
echo '{"type":"control_response","response":{"request_id":"meter","subtype":"success","response":{"rate_limits_available":true,"rate_limits":{"five_hour":{"utilization":10},"seven_day":{"utilization":20}}}}}'
`, blueDir, entered, gate)
	must(t, os.WriteFile(filepath.Join(f.home, "claude"), []byte(script), 0o700))

	// Hold a slow Refresh open on blue.
	refreshDone := make(chan error, 1)
	go func() { refreshDone <- f.Refresh(t.Context(), "blue") }()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(entered); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := os.Stat(entered); err != nil {
		t.Fatal("blue refresh did not start")
	}

	// Same-account Refresh reports already running promptly (not a 5s lock timeout).
	start := time.Now()
	err := f.Refresh(t.Context(), "blue")
	if err == nil || !strings.Contains(err.Error(), "already running") || time.Since(start) > 2*time.Second {
		t.Fatalf("expected prompt busy refusal on blue, got err=%v in %v", err, time.Since(start))
	}

	// Transfer across the pool stays exclusive while blue's reservation is live.
	if err := f.transfer(t.Context(), loopback, true); err != busy {
		t.Fatalf("expected transfer busy while refresh active, got %v", err)
	}

	// Meanwhile, a pinned turn on green renews its token and succeeds with zero cooldown!
	g := f.gateway(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer renewed-green" {
			t.Errorf("unexpected auth header: %s", r.Header.Get("Authorization"))
			w.WriteHeader(401)
			return
		}
		fmt.Fprint(w, "green-ok")
	})
	s := httptest.NewServer(g)
	defer s.Close()
	// Add a strict grant for green (p1).
	must(t, writeRecord(filepath.Join(f.source, "session_tokens.json"), map[string]grant{
		"strict-green": {Profile: "p1", Created: time.Now()},
	}))
	if got := turn(t, s.URL, "opus", "strict-green", "", 200); got != "green-ok" {
		t.Fatalf("green turn failed while blue was refreshing: %q", got)
	}
	if v := f.view(t); !v.Accounts[1].CooldownUntil.IsZero() {
		t.Fatalf("green put into cooldown: %v", v.Accounts[1].CooldownUntil)
	}

	// Release blue's refresh.
	must(t, os.Remove(gate))
	if err := <-refreshDone; err != nil {
		t.Fatalf("blue refresh failed: %v", err)
	}
}

// Finding 4: Local contention / move fence during token renewal returns 503
// without recording a provider cooldown on the account.
func TestLocalContentionNeverRecordsProviderCooldown(t *testing.T) {
	f := active(t)
	greenDir := f.ManagedAccountDir("green")
	expired := savedLogin{"expired-green", "refresh-p1", 1}
	must(t, writeRecord(filepath.Join(greenDir, credentials), expired.native("max")))
	must(t, writeRecord(filepath.Join(f.source, "session_tokens.json"), map[string]grant{
		"strict-green": {Profile: "p1", Created: time.Now()},
	}))
	// Make native claude CLI unavailable so access() fails locally without any provider response.
	must(t, os.Remove(filepath.Join(f.home, "claude")))

	g := f.gateway(t, func(w http.ResponseWriter, r *http.Request) {
		t.Error("upstream should not be called when local access fails")
		w.WriteHeader(500)
	})
	s := httptest.NewServer(g)
	defer s.Close()

	turn(t, s.URL, "opus", "strict-green", "", 503)
	v := f.view(t)
	if !v.Accounts[1].CooldownUntil.IsZero() {
		t.Fatalf("local access failure recorded provider cooldown: %v (%s)", v.Accounts[1].CooldownUntil, v.Accounts[1].CooldownReason)
	}
}
