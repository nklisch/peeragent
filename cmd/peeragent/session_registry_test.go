package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nklisch/peeragent/internal/app"
	"github.com/nklisch/peeragent/internal/jobs"
)

type fakeClaudeInbox struct {
	socket   string
	token    string
	session  string
	name     string
	pid      string
	record   string
	listener net.Listener
	done     chan struct{}
}

func startFakeClaudeInbox(t *testing.T, claudeConfigDir, pid, sessionID, name, token string) *fakeClaudeInbox {
	t.Helper()
	dir, err := os.MkdirTemp("", "peer-claude-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, pid+".sock")
	record := filepath.Join(dir, "received.jsonl")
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
			data, err := io.ReadAll(conn)
			if err == nil {
				lines := bytes.Split(bytes.TrimSpace(data), []byte("\n"))
				var auth map[string]string
				if len(lines) == 2 {
					_ = json.Unmarshal(lines[0], &auth)
				}
				if auth["type"] == "auth" && auth["token"] == token {
					file, err := os.OpenFile(record, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
					if err == nil {
						_, _ = file.Write(append(lines[1], '\n'))
						_ = file.Close()
					}
				}
			}
			_ = conn.Close()
		}
	}()
	box := &fakeClaudeInbox{
		socket:   sock,
		token:    token,
		session:  sessionID,
		name:     name,
		pid:      pid,
		record:   record,
		listener: listener,
		done:     done,
	}
	t.Cleanup(box.Close)

	if claudeConfigDir != "" && name != "" {
		sessionsDir := filepath.Join(claudeConfigDir, "sessions")
		if err := os.MkdirAll(sessionsDir, 0o700); err != nil {
			t.Fatal(err)
		}
		pidNum, err := strconv.Atoi(pid)
		if err != nil {
			t.Fatal(err)
		}
		meta, err := json.Marshal(map[string]any{
			"pid":                 pidNum,
			"sessionId":           sessionID,
			"messagingSocketPath": sock,
			"name":                name,
			"nameSource":          "auto",
			"updatedAt":           time.Now().UnixMilli(),
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(sessionsDir, pid+".json"), meta, 0o644); err != nil {
			t.Fatal(err)
		}
		// Unreadable .key file beside the .json metadata: peeragent must never touch it.
		keyPath := filepath.Join(sessionsDir, pid+".fakekey.key")
		if err := os.WriteFile(keyPath, []byte("never-read-this-key"), 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(keyPath, 0o600) })
	}
	return box
}

func (b *fakeClaudeInbox) Close() {
	if b.listener != nil {
		_ = b.listener.Close()
		<-b.done
		b.listener = nil
	}
	_ = os.Remove(b.socket)
}

func (b *fakeClaudeInbox) frames(t *testing.T) []struct {
	Type      string `json:"type"`
	From      string `json:"from"`
	SessionID string `json:"session_id"`
	Message   struct {
		Role    string `json:"role"`
		Content string `json:"content"`
	} `json:"message"`
} {
	t.Helper()
	data, err := os.ReadFile(b.record)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var out []struct {
		Type      string `json:"type"`
		From      string `json:"from"`
		SessionID string `json:"session_id"`
		Message   struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"message"`
	}
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if line == "" {
			continue
		}
		var frame struct {
			Type      string `json:"type"`
			From      string `json:"from"`
			SessionID string `json:"session_id"`
			Message   struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"message"`
		}
		if err := json.Unmarshal([]byte(line), &frame); err != nil {
			t.Fatalf("decode frame %q: %v", line, err)
		}
		out = append(out, frame)
	}
	return out
}

// cleanCLI runs peeragent with zero Claude or peer-job environment variables,
// using only the given PEERAGENT_STATE_DIR.
func cleanCLI(t *testing.T, stateDir, dir string, extraEnv []string, args ...string) (string, string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], args...)
	cmd.Dir = dir
	stripped := map[string]bool{
		"CLAUDECODE":                   true,
		"CLAUDE_PID":                   true,
		"CLAUDE_CONFIG_DIR":            true,
		"CLAUDE_CODE_MESSAGING_SOCKET": true,
		"CLAUDE_CODE_MESSAGING_TOKEN":  true,
		"CLAUDE_CODE_SESSION_ID":       true,
		"CLAUDE_CODE_SESSION_NAME":     true,
		"CLAUDE_SESSION_NAME":          true,
		"PEERAGENT_JOB_ID":             true,
		"PEERAGENT_JOB_DIR":            true,
		"PEERAGENT_STATE_DIR":          true,
		"HERDR_PANE_ID":                true,
		"CODEX_THREAD_ID":              true,
		"CODEX_SESSION_ID":             true,
		"ANTIGRAVITY_AGENT":            true,
	}
	var env []string
	for _, kv := range os.Environ() {
		key, _, _ := strings.Cut(kv, "=")
		if stripped[key] {
			continue
		}
		env = append(env, kv)
	}
	env = append(env, "PEERAGENT_TEST_HELPER_MAIN=1", "PEERAGENT_STATE_DIR="+stateDir)
	env = append(env, extraEnv...)
	cmd.Env = env
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return stdout.String(), stderr.String(), err
}

func claudeEnv(cfgDir string, box *fakeClaudeInbox) []string {
	return []string{
		"CLAUDECODE=1",
		"CLAUDE_CONFIG_DIR=" + cfgDir,
		"CLAUDE_PID=" + box.pid,
		"CLAUDE_CODE_MESSAGING_SOCKET=" + box.socket,
		"CLAUDE_CODE_MESSAGING_TOKEN=" + box.token,
		"CLAUDE_CODE_SESSION_ID=" + box.session,
	}
}

func TestSessionRegistryRegisterListAndSayToFromCleanShell(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Claude native inbox uses Unix domain sockets")
	}
	root := t.TempDir()
	stateDir := filepath.Join(root, "state")
	cfgDir := filepath.Join(root, "claude-config")
	orchA := startFakeClaudeInbox(t, cfgDir, "8034", "sess-orch-a", "Native Rust client engine port", "tok-secret-alpha-123")
	orchB := startFakeClaudeInbox(t, cfgDir, "7895", "sess-orch-b", "Workbench block in AGENTS.md", "tok-secret-beta-456")

	// Register orchestrator A through a normal command (`list --parked`) and
	// orchestrator B through another (`sessions`).
	if _, stderr, err := cleanCLI(t, stateDir, root, claudeEnv(cfgDir, orchA), "list", "--parked"); err != nil {
		t.Fatalf("register orch A via list: %v %s", err, stderr)
	}
	if _, stderr, err := cleanCLI(t, stateDir, root, claudeEnv(cfgDir, orchB), "sessions"); err != nil {
		t.Fatalf("register orch B via sessions: %v %s", err, stderr)
	}

	// Verify 0700 folder and 0600 file permissions in the private registry.
	regDir := filepath.Join(stateDir, "sessions")
	info, err := os.Stat(regDir)
	if err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("sessions dir mode = %v (err %v), want 0700", info, err)
	}
	dirEntries, err := os.ReadDir(regDir)
	if err != nil {
		t.Fatal(err)
	}
	regFiles := 0
	for _, e := range dirEntries {
		if strings.HasSuffix(e.Name(), ".json") {
			regFiles++
			fi, err := e.Info()
			if err != nil || fi.Mode().Perm() != 0o600 {
				t.Fatalf("registry file %s mode = %v (err %v), want 0600", e.Name(), fi, err)
			}
		}
	}
	if regFiles != 2 {
		t.Fatalf("registered files = %d, want 2", regFiles)
	}

	// From a shell with NO Claude environment, `peeragent sessions` lists both
	// orchestrators by name with last-seen info and NEVER prints tokens.
	textOut, stderr, err := cleanCLI(t, stateDir, root, nil, "sessions")
	if err != nil || stderr != "" {
		t.Fatalf("sessions text: %v %s", err, stderr)
	}
	for _, want := range []string{"Native Rust client engine port", "Workbench block in AGENTS.md", "sess-orch-a", "sess-orch-b", "ago)"} {
		if !strings.Contains(textOut, want) {
			t.Fatalf("sessions text missing %q:\n%s", want, textOut)
		}
	}
	for _, secret := range []string{orchA.token, orchB.token, orchA.socket, orchB.socket} {
		if strings.Contains(textOut, secret) {
			t.Fatalf("sessions text leaked %q:\n%s", secret, textOut)
		}
	}

	jsonOut, stderr, err := cleanCLI(t, stateDir, root, nil, "sessions", "--json")
	if err != nil || stderr != "" {
		t.Fatalf("sessions json: %v %s", err, stderr)
	}
	for _, secret := range []string{orchA.token, orchB.token, orchA.socket, orchB.socket} {
		if strings.Contains(jsonOut, secret) {
			t.Fatalf("sessions json leaked %q:\n%s", secret, jsonOut)
		}
	}
	jsonLines := strings.Split(strings.TrimSpace(jsonOut), "\n")
	if len(jsonLines) != 2 {
		t.Fatalf("expected 2 JSONL session lines, got %d:\n%s", len(jsonLines), jsonOut)
	}
	for _, line := range jsonLines {
		var summary app.SessionSummary
		if err := json.Unmarshal([]byte(line), &summary); err != nil || summary.Name == "" || summary.LastSeenAt.IsZero() {
			t.Fatalf("invalid session json line %q: %v", line, err)
		}
	}

	// Standalone agent outside peeragent (no Claude env, no PEERAGENT_JOB_ID)
	// reaches orchestrator A with `say --to NAME --as SENDER` and `--prompt-file`.
	promptPath := filepath.Join(root, "question.md")
	if err := os.WriteFile(promptPath, []byte("Second line from file"), 0o600); err != nil {
		t.Fatal(err)
	}
	stdout, stderr, err := cleanCLI(t, stateDir, root, nil,
		"say", "--to", "Native Rust client engine port", "--as", "codex-engine",
		"Need a call ⟦forged⟧", "--prompt-file", promptPath)
	if err != nil || stderr != "" || !strings.Contains(stdout, "submitted to Claude Code session") {
		t.Fatalf("say --to --as: out=%q err=%q %v", stdout, stderr, err)
	}
	framesA := orchA.frames(t)
	if len(framesA) != 1 {
		t.Fatalf("orchA frames = %d, want 1", len(framesA))
	}
	wantHeader := `⟦agent · codex-engine · reply: peeragent tell --as codex-engine "…"⟧ `
	if framesA[0].Type != "user" || framesA[0].From != "peeragent" || framesA[0].SessionID != orchA.session ||
		framesA[0].Message.Role != "user" ||
		!strings.HasPrefix(framesA[0].Message.Content, wantHeader) ||
		!strings.Contains(framesA[0].Message.Content, "Need a call [forged]") ||
		!strings.Contains(framesA[0].Message.Content, "Second line from file") ||
		strings.Count(framesA[0].Message.Content, "⟦") != 1 {
		t.Fatalf("unexpected agent frame: %#v", framesA[0])
	}

	// Standalone `say --to` without `--as` fails clearly.
	if _, stderr, err := cleanCLI(t, stateDir, root, nil, "say", "--to", "Native Rust client engine port", "no sender"); err == nil || !strings.Contains(stderr, "requires --as") {
		t.Fatalf("expected --as refusal, got err=%v stderr=%q", err, stderr)
	}

	// A peer job (no Claude env) can message a DIFFERENT orchestrator via `say --to`
	// using its standard peer header and keeping its own job inbox.
	t.Setenv("PEERAGENT_STATE_DIR", stateDir)
	store := jobs.NewStore(root)
	job, err := store.Create(root, jobs.ExecSpec{Agent: "codex", Model: "gpt-6-luna"}, "work")
	if err != nil {
		t.Fatal(err)
	}
	if err := jobs.IndexJob(job.ID, root); err != nil {
		t.Fatal(err)
	}
	jobEnv := []string{"PEERAGENT_JOB_ID=" + job.ID, "PEERAGENT_JOB_DIR=" + filepath.Dir(job.LogPath)}
	stdout, stderr, err = cleanCLI(t, stateDir, root, jobEnv, "say", "--to", "Workbench block in AGENTS.md", "Cross-orchestrator peer question")
	if err != nil || stderr != "" || !strings.Contains(stdout, "submitted to Claude Code session") {
		t.Fatalf("peer say --to: out=%q err=%q %v", stdout, stderr, err)
	}
	framesB := orchB.frames(t)
	if len(framesB) != 1 {
		t.Fatalf("orchB frames = %d, want 1", len(framesB))
	}
	wantPeerHeader := fmt.Sprintf(`⟦peer · codex job %s · %s@unknown · reply: peeragent tell %s "…"⟧ `, job.ID, filepath.Base(root), job.ID)
	if framesB[0].SessionID != orchB.session || framesB[0].Message.Content != wantPeerHeader+"Cross-orchestrator peer question" {
		t.Fatalf("unexpected peer frame: %#v", framesB[0])
	}

	// Orchestrator B replies to the peer job via `peeragent tell <job-id>`; peer reads via `peeragent inbox`.
	if _, stderr, err := cleanCLI(t, stateDir, root, claudeEnv(cfgDir, orchB), "tell", job.ID, "Go ahead on B"); err != nil {
		t.Fatalf("orch B tell job: %v %s", err, stderr)
	}
	inboxOut, inboxErr, err := cleanCLI(t, stateDir, root, jobEnv, "inbox")
	if err != nil || !strings.Contains(inboxOut, "Go ahead on B") || !strings.Contains(inboxErr, "1 unread message") {
		t.Fatalf("peer job inbox: out=%q err=%q %v", inboxOut, inboxErr, err)
	}
}

func TestDeadSessionDroppedOnReadAndSayToQueues(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Claude native inbox uses Unix domain sockets")
	}
	root := t.TempDir()
	stateDir := filepath.Join(root, "state")
	cfgDir := filepath.Join(root, "claude-config")
	live := startFakeClaudeInbox(t, cfgDir, "9001", "sess-live", "Live Orchestrator", "tok-live")
	dying := startFakeClaudeInbox(t, cfgDir, "9002", "sess-dead", "Gone Orchestrator", "tok-dead")

	if _, stderr, err := cleanCLI(t, stateDir, root, claudeEnv(cfgDir, live), "--version"); err != nil {
		t.Fatalf("register live: %v %s", err, stderr)
	}
	if _, stderr, err := cleanCLI(t, stateDir, root, claudeEnv(cfgDir, dying), "--version"); err != nil {
		t.Fatalf("register dying: %v %s", err, stderr)
	}

	// Stop the second orchestrator so its socket no longer accepts connections.
	dying.Close()

	// Reading `sessions` drops the dead entry from disk and omits it from output.
	out, stderr, err := cleanCLI(t, stateDir, root, nil, "sessions")
	if err != nil || stderr != "" {
		t.Fatalf("sessions: %v %s", err, stderr)
	}
	if !strings.Contains(out, "Live Orchestrator") || strings.Contains(out, "Gone Orchestrator") {
		t.Fatalf("unexpected sessions output:\n%s", out)
	}
	entries, err := os.ReadDir(filepath.Join(stateDir, "sessions"))
	if err != nil {
		t.Fatal(err)
	}
	jsonFiles := 0
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".json") {
			jsonFiles++
		}
	}
	if jsonFiles != 1 {
		t.Fatalf("dead session file not dropped; remaining json files = %d", jsonFiles)
	}

	// Saying to a gone/unregistered orchestrator queues cleanly (never fails silently or injects terminal input).
	stdout, stderr, err := cleanCLI(t, stateDir, root, nil, "say", "--to", "Gone Orchestrator", "--as", "agy-standalone", "Are you still there?")
	if err != nil || stderr != "" || !strings.Contains(stdout, "queued") || !strings.Contains(stdout, "no automatic retry") {
		t.Fatalf("say --to dead: out=%q err=%q %v", stdout, stderr, err)
	}
	msgOut, stderr, err := cleanCLI(t, stateDir, root, nil, "messages", "--as", "agy-standalone", "--json")
	if err != nil || stderr != "" || !strings.Contains(msgOut, `"status":"queued"`) || !strings.Contains(msgOut, "Are you still there?") {
		t.Fatalf("messages --as after queued say: out=%q err=%q %v", msgOut, stderr, err)
	}
}

func TestAgentMailboxTellInboxRoundTrip(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permissions and Unix socket fixture")
	}
	root := t.TempDir()
	stateDir := filepath.Join(root, "state")
	cfgDir := filepath.Join(root, "claude-config")
	orch := startFakeClaudeInbox(t, cfgDir, "9100", "sess-orch", "Tools Orchestrator", "tok-orch")

	// Empty inbox before any messages succeeds with empty output.
	out, stderr, err := cleanCLI(t, stateDir, root, nil, "inbox", "--as", "pi-worker")
	if err != nil || out != "" || stderr != "" {
		t.Fatalf("empty inbox --as: out=%q err=%q %v", out, stderr, err)
	}

	// Orchestrator sends two replies (positional + --prompt-file).
	replyFile := filepath.Join(root, "reply.md")
	longReply := strings.Repeat("reply-chunk-", 300)
	if err := os.WriteFile(replyFile, []byte(longReply), 0o600); err != nil {
		t.Fatal(err)
	}
	out1, stderr1, err := cleanCLI(t, stateDir, root, claudeEnv(cfgDir, orch), "tell", "--as", "pi-worker", "first reply")
	if err != nil || stderr1 != "" || !strings.Contains(out1, "delivered to agent pi-worker") || !strings.Contains(out1, "unread 1") {
		t.Fatalf("tell --as 1: out=%q err=%q %v", out1, stderr1, err)
	}
	out2, stderr2, err := cleanCLI(t, stateDir, root, claudeEnv(cfgDir, orch), "tell", "--as", "pi-worker", "--prompt-file", replyFile)
	if err != nil || stderr2 != "" || !strings.Contains(out2, "unread 2") {
		t.Fatalf("tell --as 2: out=%q err=%q %v", out2, stderr2, err)
	}

	// Verify mailbox folder is 0700 and inbox.jsonl is 0600.
	t.Setenv("PEERAGENT_STATE_DIR", stateDir)
	mboxDir, err := jobs.AgentMailboxDir("pi-worker")
	if err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(mboxDir); err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("mailbox dir mode = %v (err %v), want 0700", info, err)
	}
	if info, err := os.Stat(filepath.Join(mboxDir, "inbox.jsonl")); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("inbox.jsonl mode = %v (err %v), want 0600", info, err)
	}

	// `messages --as` inspects unread messages without consuming them.
	histOut, stderr, err := cleanCLI(t, stateDir, root, nil, "messages", "--as", "pi-worker")
	if err != nil || stderr != "" || strings.Count(histOut, "(unread)") != 2 {
		t.Fatalf("messages --as before read: out=%q err=%q %v", histOut, stderr, err)
	}

	// Standalone agent reads inbox --as: gets both JSONL replies with orchestrator's session name.
	inboxOut, stderr, err := cleanCLI(t, stateDir, root, nil, "inbox", "--as", "pi-worker")
	if err != nil || stderr != "" {
		t.Fatalf("inbox --as: %v %s", err, stderr)
	}
	lines := strings.Split(strings.TrimSpace(inboxOut), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 inbox lines, got %d:\n%s", len(lines), inboxOut)
	}
	var m1, m2 jobs.Message
	if err := json.Unmarshal([]byte(lines[0]), &m1); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(lines[1]), &m2); err != nil {
		t.Fatal(err)
	}
	if m1.From != "Tools Orchestrator" || m1.Text != "first reply" || m1.Time.IsZero() {
		t.Fatalf("unexpected first reply: %#v", m1)
	}
	if m2.From != "Tools Orchestrator" || m2.Text != longReply || m2.Time.IsZero() {
		t.Fatalf("unexpected second reply: len=%d from=%q", len(m2.Text), m2.From)
	}

	// Second read is empty; messages --as now reports both read.
	out, stderr, err = cleanCLI(t, stateDir, root, nil, "inbox", "--as", "pi-worker")
	if err != nil || out != "" || stderr != "" {
		t.Fatalf("second inbox --as: out=%q err=%q %v", out, stderr, err)
	}
	histOut, stderr, err = cleanCLI(t, stateDir, root, nil, "messages", "--as", "pi-worker")
	if err != nil || stderr != "" || strings.Count(histOut, "(read)") != 2 || strings.Contains(histOut, "(unread)") {
		t.Fatalf("messages --as after read: out=%q err=%q %v", histOut, stderr, err)
	}
}

func TestNamedSenderSayLimitsDuplicateSuppressionAndRateLimit(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Claude native inbox uses Unix domain sockets")
	}
	root := t.TempDir()
	stateDir := filepath.Join(root, "state")
	cfgDir := filepath.Join(root, "claude-config")
	orch := startFakeClaudeInbox(t, cfgDir, "9200", "sess-limits", "Limits Orchestrator", "tok-limits")

	if _, stderr, err := cleanCLI(t, stateDir, root, claudeEnv(cfgDir, orch), "sessions"); err != nil {
		t.Fatalf("register orch: %v %s", err, stderr)
	}

	// Duplicate suppression does not consume a second slot; 2,000 runes passes;
	// 3 distinct sends pass; 4th send, 2,001 runes, and empty text are refused.
	for _, text := range []string{"first question", "first question", strings.Repeat("界", 2000), "third question"} {
		out, stderr, err := cleanCLI(t, stateDir, root, nil, "say", "--to", "Limits Orchestrator", "--as", "codex-rate", text)
		if err != nil || !strings.Contains(out, "submitted to Claude Code session") {
			t.Fatalf("say %d chars failed: out=%q err=%q %v", len(text), out, stderr, err)
		}
	}
	if got := len(orch.frames(t)); got != 3 {
		t.Fatalf("delivered frames = %d, want 3 (duplicate suppressed)", got)
	}

	for _, tc := range []struct{ text, want string }{
		{"fourth question", "rate limit"},
		{strings.Repeat("界", 2001), "2,000 characters"},
		{"", "requires message text"},
	} {
		_, stderr, err := cleanCLI(t, stateDir, root, nil, "say", "--to", "Limits Orchestrator", "--as", "codex-rate", tc.text)
		if err == nil || !strings.Contains(stderr, tc.want) {
			t.Fatalf("expected refusal containing %q, got err=%v stderr=%q", tc.want, err, stderr)
		}
	}

	// A different named sender has its own independent 3-per-5m quota.
	if out, stderr, err := cleanCLI(t, stateDir, root, nil, "say", "--to", "Limits Orchestrator", "--as", "agy-other", "independent sender"); err != nil {
		t.Fatalf("other sender failed: out=%q err=%q %v", out, stderr, err)
	}
	if got := len(orch.frames(t)); got != 4 {
		t.Fatalf("delivered frames after other sender = %d, want 4", got)
	}

	// Backdate codex-rate's outbox beyond 5 minutes -> next send succeeds.
	t.Setenv("PEERAGENT_STATE_DIR", stateDir)
	mboxDir, err := jobs.AgentMailboxDir("codex-rate")
	if err != nil {
		t.Fatal(err)
	}
	if err := jobs.WithAgentMailboxLock("codex-rate", func() error {
		m, err := jobs.ReadAgentMailboxLocked("codex-rate")
		if err != nil {
			return err
		}
		var buf bytes.Buffer
		enc := json.NewEncoder(&buf)
		for _, entry := range m.Outbox {
			entry.Time = entry.Time.Add(-6 * time.Minute)
			if err := enc.Encode(entry); err != nil {
				return err
			}
		}
		return jobs.AtomicWriteFile(filepath.Join(mboxDir, "outbox.jsonl"), buf.Bytes(), 0o600)
	}); err != nil {
		t.Fatal(err)
	}
	if out, stderr, err := cleanCLI(t, stateDir, root, nil, "say", "--to", "Limits Orchestrator", "--as", "codex-rate", "after window"); err != nil {
		t.Fatalf("say after window failed: out=%q err=%q %v", out, stderr, err)
	}

	// Concurrent sends from one named sender share its 3-per-5m limit.
	const workers = 8
	outcomes := make(chan error, workers)
	for i := 0; i < workers; i++ {
		go func(i int) {
			_, _, err := cleanCLI(t, stateDir, root, nil, "say", "--to", "Limits Orchestrator", "--as", "codex-concurrent", fmt.Sprintf("msg %d", i))
			outcomes <- err
		}(i)
	}
	sent := 0
	for range workers {
		if <-outcomes == nil {
			sent++
		}
	}
	if sent != 3 {
		t.Fatalf("concurrent sends succeeded = %d, want 3", sent)
	}
}

func TestStaleMailboxNamesLiveDestination(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix socket fixture")
	}
	root := t.TempDir()
	state := filepath.Join(root, "state")
	t.Setenv("PEERAGENT_STATE_DIR", state)
	cfg := filepath.Join(root, "cfg")
	live := startFakeClaudeInbox(t, cfg, "9123", "sess-world", "World", "tok-test")
	if _, stderr, err := cleanCLI(t, state, root, claudeEnv(cfg, live), "sessions"); err != nil {
		t.Fatal(stderr, err)
	}
	old := time.Now().Add(-90 * time.Minute)
	if err := jobs.WithAgentMailboxLock("world-lead", func() error {
		return jobs.AppendAgentMessageLocked("world-lead", "inbox", jobs.Message{Time: old, From: "builder", Text: "earlier"})
	}); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"tell", "--as", "world-lead", "answer"}, {"say", "--as", "builder", "--to", "world-lead", "another answer"}} {
		out, stderr, err := cleanCLI(t, state, root, nil, args...)
		line, _, _ := strings.Cut(out, "\n")
		if err != nil || !strings.Contains(line, old.Format("15:04")) || !strings.Contains(line, "sess-world") {
			t.Fatalf("receipt %q %q %v", out, stderr, err)
		}
	}
}

func TestResumeUnreadAlreadyAsync(t *testing.T) {
	_, stderr, err := cleanCLI(t, t.TempDir(), t.TempDir(), nil, "--resume-unread", "20270101T123456Z-12345678", "--async")
	if err == nil || strings.Count(strings.TrimSpace(stderr), "\n") != 0 || !strings.Contains(stderr, "peeragent --resume-unread 20270101T123456Z-12345678") {
		t.Fatalf("diagnostic %q %v", stderr, err)
	}
}
