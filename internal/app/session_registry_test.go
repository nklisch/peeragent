package app

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func startFakeClaudeSocket(t *testing.T) (string, func()) {
	t.Helper()
	dir, err := os.MkdirTemp("", "peer-sess-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "inbox.sock")
	listener, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			_ = conn.Close()
		}
	}()
	closeOnce := func() {
		_ = listener.Close()
		<-done
	}
	t.Cleanup(closeOnce)
	return sock, closeOnce
}

func TestResolveClaudeSessionNamePrecedenceAndKeyIsolation(t *testing.T) {
	root := t.TempDir()
	cfgDir := filepath.Join(root, "claude-config")
	sessionsDir := filepath.Join(cfgDir, "sessions")
	if err := os.MkdirAll(sessionsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLAUDE_CONFIG_DIR", cfgDir)
	t.Setenv("CLAUDE_CODE_SESSION_NAME", "")
	t.Setenv("CLAUDE_SESSION_NAME", "")

	// Place a .key file that must never be opened (unreadable on Unix).
	keyPath := filepath.Join(sessionsDir, "4242.deadbeef.key")
	if err := os.WriteFile(keyPath, []byte("must-never-be-read"), 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(keyPath, 0o600) })

	meta, _ := json.Marshal(map[string]any{
		"pid":                 4242,
		"sessionId":           "sess-4242",
		"messagingSocketPath": filepath.Join(root, "4242.sock"),
		"name":                "Engine architecture",
		"updatedAt":           100,
	})
	if err := os.WriteFile(filepath.Join(sessionsDir, "4242.json"), meta, 0o644); err != nil {
		t.Fatal(err)
	}

	// Direct lookup via CLAUDE_PID.
	if got := resolveClaudeSessionName("4242", "sess-4242", filepath.Join(root, "4242.sock")); got != "Engine architecture" {
		t.Fatalf("got %q, want %q", got, "Engine architecture")
	}
	// Scan lookup without CLAUDE_PID.
	if got := resolveClaudeSessionName("", "sess-4242", filepath.Join(root, "4242.sock")); got != "Engine architecture" {
		t.Fatalf("scan got %q, want %q", got, "Engine architecture")
	}
	// Recycled PID whose sessionId contradicts env must not hijack the old name.
	if got := resolveClaudeSessionName("4242", "sess-other", filepath.Join(root, "other.sock")); got != "sess-other" {
		t.Fatalf("recycled pid got %q, want fallback session id %q", got, "sess-other")
	}
	// Environment variable fallback when sessions/*.json has no match.
	t.Setenv("CLAUDE_CODE_SESSION_NAME", "Env Fallback Name")
	if got := resolveClaudeSessionName("", "sess-env", filepath.Join(root, "env.sock")); got != "Env Fallback Name" {
		t.Fatalf("env fallback got %q, want %q", got, "Env Fallback Name")
	}
	// Session ID fallback when neither file nor env supplies a name.
	t.Setenv("CLAUDE_CODE_SESSION_NAME", "")
	if got := resolveClaudeSessionName("", "sess-id-only", filepath.Join(root, "only.sock")); got != "sess-id-only" {
		t.Fatalf("id fallback got %q, want %q", got, "sess-id-only")
	}
}

func TestRegisterSessionPermissionsDeduplicationAndAmbiguity(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix socket listener and POSIX permissions")
	}
	stateDir := t.TempDir()
	cfgDir := filepath.Join(t.TempDir(), "claude-config")
	t.Setenv("PEERAGENT_STATE_DIR", stateDir)
	t.Setenv("CLAUDE_CONFIG_DIR", cfgDir)
	t.Setenv("PEERAGENT_JOB_ID", "")
	t.Setenv("PEERAGENT_JOB_DIR", "")
	t.Setenv("CODEX_THREAD_ID", "")
	t.Setenv("CODEX_SESSION_ID", "")
	t.Setenv("ANTIGRAVITY_AGENT", "")

	sockA, _ := startFakeClaudeSocket(t)
	sockB, _ := startFakeClaudeSocket(t)

	// Non-Claude environments must not register.
	t.Setenv("CLAUDECODE", "1")
	t.Setenv("CLAUDE_CODE_MESSAGING_SOCKET", sockA)
	t.Setenv("CLAUDE_CODE_MESSAGING_TOKEN", "secret-alpha")
	t.Setenv("CLAUDE_CODE_SESSION_ID", "session-a")
	t.Setenv("CODEX_THREAD_ID", "codex-1")
	if err := RegisterCurrentClaudeSession(); err != nil {
		t.Fatal(err)
	}
	if list, err := ListRegisteredSessions(context.Background()); err != nil || len(list) != 0 {
		t.Fatalf("codex env registered session: %#v %v", list, err)
	}
	t.Setenv("CODEX_THREAD_ID", "")

	// Register session A with name "Alpha".
	t.Setenv("CLAUDE_CODE_SESSION_NAME", "Alpha")
	if err := RegisterCurrentClaudeSession(); err != nil {
		t.Fatal(err)
	}

	// Verify 0700 folder and 0600 file permissions.
	regDir := filepath.Join(stateDir, "sessions")
	dirInfo, err := os.Stat(regDir)
	if err != nil || dirInfo.Mode().Perm() != 0o700 {
		t.Fatalf("registry dir mode = %v (err %v), want 0700", dirInfo, err)
	}
	entries, err := os.ReadDir(regDir)
	if err != nil {
		t.Fatal(err)
	}
	jsonCount := 0
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".json") {
			jsonCount++
			info, err := entry.Info()
			if err != nil || info.Mode().Perm() != 0o600 {
				t.Fatalf("entry %s mode = %v (err %v), want 0600", entry.Name(), info, err)
			}
		}
	}
	if jsonCount != 1 {
		t.Fatalf("json files = %d, want 1", jsonCount)
	}

	// Renaming session A updates in place with no duplicate.
	t.Setenv("CLAUDE_CODE_SESSION_NAME", "Alpha Renamed")
	if err := RegisterCurrentClaudeSession(); err != nil {
		t.Fatal(err)
	}
	list, err := ListRegisteredSessions(context.Background())
	if err != nil || len(list) != 1 || list[0].Name != "Alpha Renamed" || list[0].SessionID != "session-a" {
		t.Fatalf("after rename: %#v %v", list, err)
	}

	// Register session B with the same name -> ambiguous by name, unique by session ID.
	t.Setenv("CLAUDE_CODE_MESSAGING_SOCKET", sockB)
	t.Setenv("CLAUDE_CODE_MESSAGING_TOKEN", "secret-beta")
	t.Setenv("CLAUDE_CODE_SESSION_ID", "session-b")
	t.Setenv("CLAUDE_CODE_SESSION_NAME", "Alpha Renamed")
	if err := RegisterCurrentClaudeSession(); err != nil {
		t.Fatal(err)
	}
	if _, err := lookupRegisteredSession(context.Background(), "Alpha Renamed"); !errors.Is(err, errSessionAmbiguous) || !strings.Contains(err.Error(), "session-a") || !strings.Contains(err.Error(), "session-b") {
		t.Fatalf("expected ambiguity listing both ids, got %v", err)
	}
	got, err := lookupRegisteredSession(context.Background(), "session-b")
	if err != nil || got.SessionID != "session-b" {
		t.Fatalf("lookup by session id: %#v %v", got, err)
	}

	// Case-insensitive match when unique.
	t.Setenv("CLAUDE_CODE_SESSION_NAME", "Unique Target")
	if err := RegisterCurrentClaudeSession(); err != nil {
		t.Fatal(err)
	}
	got, err = lookupRegisteredSession(context.Background(), "unique target")
	if err != nil || got.Name != "Unique Target" {
		t.Fatalf("case-insensitive lookup: %#v %v", got, err)
	}

	// Formatted text never contains tokens.
	list, err = ListRegisteredSessions(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	formatted := FormatSessionsText(list, time.Now().UTC())
	if strings.Contains(formatted, "secret-alpha") || strings.Contains(formatted, "secret-beta") {
		t.Fatalf("token leaked into FormatSessionsText: %s", formatted)
	}
	rawJSON, _ := json.Marshal(list)
	if strings.Contains(string(rawJSON), "secret-alpha") || strings.Contains(string(rawJSON), "secret-beta") || strings.Contains(string(rawJSON), sockA) {
		t.Fatalf("secret or socket leaked into SessionSummary JSON: %s", rawJSON)
	}
}
