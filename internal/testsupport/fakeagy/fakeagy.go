// Package fakeagy is a scripted stand-in for `agy acp`: a copy of a test
// binary named agy serves ACP over its standard streams as a per-test script
// says, and records what it was sent. Its offers follow a signed-in agy 1.5.21.
package fakeagy

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

const (
	// ScriptEnv names the JSON script file; RecordEnv the JSON-lines record.
	ScriptEnv = "PEERAGENT_FAKE_AGY_SCRIPT"
	RecordEnv = "PEERAGENT_FAKE_AGY_RECORD"
)

type RPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// Script says how the fake answers. Updates are the turn's session/update
// payloads, sent before the prompt's answer; Reply, when set, is sent last as
// one agent message.
type Script struct {
	Version     string           `json:"version,omitempty"`
	SessionID   string           `json:"session_id,omitempty"`
	NewError    *RPCError        `json:"new_error,omitempty"`
	ResumeError *RPCError        `json:"resume_error,omitempty"`
	LoadError   *RPCError        `json:"load_error,omitempty"`
	PromptError *RPCError        `json:"prompt_error,omitempty"`
	Updates     []map[string]any `json:"updates,omitempty"`
	Reply       string           `json:"reply,omitempty"`
	StopReason  string           `json:"stop_reason,omitempty"`
	// HoldPrompt keeps the prompt open until session/cancel arrives.
	HoldPrompt bool `json:"hold_prompt,omitempty"`
	// Log is written to the --log-file agy was given.
	Log string `json:"log,omitempty"`
	// NoModelChoice offers no model option, as agy does offline.
	NoModelChoice bool `json:"no_model_choice,omitempty"`
	// ByAccount replaces the script for an agy started with --gemini-dir
	// naming a folder of that base name: one pool account each.
	ByAccount map[string]Script `json:"by_account,omitempty"`
	// LoginCode is the code `--login` waits for; RequireSignIn answers
	// session/new with -32000 until a --login on the folder succeeded.
	LoginCode     string `json:"login_code,omitempty"`
	RequireSignIn bool   `json:"require_sign_in,omitempty"`
	// LoginEmail is the Google account a --login names in its log, as agy
	// 1.5.21 does ("applyAuthResult: email=...").
	LoginEmail string `json:"login_email,omitempty"`
}

// LoginLink is the link the fake's --login prints.
const LoginLink = "https://accounts.google.com/o/oauth2/auth?client_id=fake&redirect_uri=https%3A%2F%2Fantigravity.google%2Foauth-callback&state=s"

// tokenFile is what a successful fake sign-in writes beneath the folder.
const tokenFile = "antigravity-acp/antigravity-oauth-token"

// Entry is one line of the record: the process start (PID, Args, JobID), or
// one message it was sent.
type Entry struct {
	PID   int      `json:"pid,omitempty"`
	Args  []string `json:"args,omitempty"`
	JobID string   `json:"job_id,omitempty"`
	// SSHConnection and Display are the start's environment.
	SSHConnection string          `json:"ssh_connection,omitempty"`
	Display       string          `json:"display,omitempty"`
	Method        string          `json:"method,omitempty"`
	Params        json.RawMessage `json:"params,omitempty"`
}

// Text is an agent_message_chunk update.
func Text(text string) map[string]any {
	return map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": text}}
}

// Tool is a tool_call update.
func Tool(title string) map[string]any {
	return map[string]any{"sessionUpdate": "tool_call", "toolCallId": "call-" + title, "title": title, "kind": "execute", "status": "in_progress"}
}

// Use installs script for the fake agy processes this test starts, and
// returns the record's path.
func Use(t *testing.T, dir string, script Script) string {
	t.Helper()
	data, err := json.Marshal(script)
	if err != nil {
		t.Fatal(err)
	}
	path := dir + string(os.PathSeparator) + "fake-agy-script.json"
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	record := dir + string(os.PathSeparator) + "fake-agy-record.jsonl"
	t.Setenv(ScriptEnv, path)
	t.Setenv(RecordEnv, record)
	return record
}

// Read returns the record's entries.
func Read(t *testing.T, record string) []Entry {
	t.Helper()
	data, err := os.ReadFile(record)
	if err != nil {
		t.Fatal(err)
	}
	var entries []Entry
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		var entry Entry
		if line != "" && json.Unmarshal([]byte(line), &entry) == nil {
			entries = append(entries, entry)
		}
	}
	return entries
}

// Main serves the script named by ScriptEnv.
func Main() {
	var script Script
	if data, err := os.ReadFile(os.Getenv(ScriptEnv)); err == nil {
		_ = json.Unmarshal(data, &script)
	}
	Serve(script)
}

// GeminiDir is the --gemini-dir an agy start was given.
func GeminiDir(args []string) string {
	for i, arg := range args {
		if arg == "--gemini-dir" && i+1 < len(args) {
			return args[i+1]
		}
	}
	return ""
}

// Serve answers ACP on stdin and stdout until stdin closes.
func Serve(script Script) {
	dir := GeminiDir(os.Args)
	if override, ok := script.ByAccount[filepath.Base(dir)]; ok && dir != "" {
		override.LoginCode, override.RequireSignIn, override.LoginEmail = script.LoginCode, script.RequireSignIn, script.LoginEmail
		script = override
	}
	for _, arg := range os.Args {
		if arg == "--login" {
			login(script, dir)
			return
		}
	}
	if script.Version == "" {
		script.Version = "1.5.21"
	}
	if script.SessionID == "" {
		script.SessionID = "acp-session-1"
	}
	if script.StopReason == "" {
		script.StopReason = "end_turn"
	}
	s := &server{script: script, dir: dir, out: bufio.NewWriter(os.Stdout), current: map[string]string{"model": "gemini-4-neon", "thought_level": "high", "mode": "default"}}
	s.record(startEntry())
	for i, arg := range os.Args {
		if arg == "--log-file" && i+1 < len(os.Args) && script.Log != "" {
			_ = os.WriteFile(os.Args[i+1], []byte(script.Log), 0o600)
		}
	}
	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 1024*1024), 64*1024*1024)
	for scanner.Scan() {
		var msg struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if json.Unmarshal(scanner.Bytes(), &msg) != nil || msg.Method == "" {
			continue
		}
		s.record(Entry{Method: msg.Method, Params: msg.Params})
		s.handle(msg.ID, msg.Method, msg.Params)
	}
}

func startEntry() Entry {
	return Entry{PID: os.Getpid(), Args: os.Args[1:], JobID: os.Getenv("PEERAGENT_JOB_ID"), SSHConnection: os.Getenv("SSH_CONNECTION"), Display: os.Getenv("DISPLAY")}
}

// login is `agy acp --login`: it prints Google's link, waits for the code on
// stdin, and keeps a sign-in in the folder when the code is right.
func login(script Script, dir string) {
	(&server{}).record(startEntry())
	fmt.Println("Please visit the following URL to authorize the application:")
	fmt.Println()
	fmt.Println(LoginLink)
	fmt.Println()
	fmt.Print("Enter the authorization code: ")
	code, _ := bufio.NewReader(os.Stdin).ReadString('\n')
	code = strings.TrimSpace(code)
	if code == "" || script.LoginCode != "" && code != script.LoginCode {
		fmt.Fprintln(os.Stderr, "Failed to authenticate: invalid authorization code")
		os.Exit(1)
	}
	if err := os.WriteFile(filepath.Join(dir, filepath.FromSlash(tokenFile)), []byte("fake sign-in"), 0o600); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if script.LoginEmail != "" {
		logDir := filepath.Join(dir, "antigravity-acp", "log")
		line := fmt.Sprintf("I1201 20:05:54.127462      33 server_oauth.go:221] applyAuthResult: email=%s, authMethod=consumer, quotaProject=\n", script.LoginEmail)
		if os.MkdirAll(logDir, 0o700) == nil {
			_ = os.WriteFile(filepath.Join(logDir, fmt.Sprintf("acp-login-20261201_200554-%d.log", os.Getpid())), []byte(line), 0o600)
		}
	}
	fmt.Println("Authentication successful.")
}

type server struct {
	dir     string
	script  Script
	out     *bufio.Writer
	mu      sync.Mutex
	current map[string]string
	held    json.RawMessage
	session string
}

func (s *server) record(entry Entry) {
	path := os.Getenv(RecordEnv)
	if path == "" {
		return
	}
	data, _ := json.Marshal(entry)
	file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return
	}
	_, _ = file.Write(append(data, '\n'))
	_ = file.Close()
}

func (s *server) send(msg map[string]any) {
	msg["jsonrpc"] = "2.0"
	data, _ := json.Marshal(msg)
	s.mu.Lock()
	defer s.mu.Unlock()
	_, _ = s.out.Write(append(data, '\n'))
	_ = s.out.Flush()
}

func (s *server) answer(id json.RawMessage, result any, rerr *RPCError) {
	if rerr != nil {
		s.send(map[string]any{"id": id, "error": rerr})
		return
	}
	s.send(map[string]any{"id": id, "result": result})
}

func values(ids ...string) []map[string]any {
	var out []map[string]any
	for _, id := range ids {
		out = append(out, map[string]any{"value": id, "name": id})
	}
	return out
}

func (s *server) configOptions() []map[string]any {
	options := []map[string]any{
		{"id": "thought_level", "name": "Thinking Level", "category": "thought_level", "type": "select", "currentValue": s.current["thought_level"], "options": values("low", "medium", "high", "xhigh")},
		{"id": "mode", "name": "Mode", "category": "mode", "type": "select", "currentValue": s.current["mode"], "options": values("default", "accept-edits", "auto", "plan")},
	}
	if !s.script.NoModelChoice {
		options = append([]map[string]any{{"id": "model", "name": "Model", "category": "model", "type": "select", "currentValue": s.current["model"],
			"options": values("gemini-4-neon", "gemini-4-carbon", "gemini-4-hydrogen", "claude-opus-5-5", "claude-sonnet-5-5")}}, options...)
	}
	return options
}

func (s *server) open(id string) map[string]any {
	s.session = id
	return map[string]any{
		"sessionId":     id,
		"modes":         map[string]any{"currentModeId": s.current["mode"], "availableModes": []map[string]any{{"id": "default"}, {"id": "accept-edits"}, {"id": "auto"}, {"id": "plan"}}},
		"configOptions": s.configOptions(),
	}
}

func (s *server) handle(id json.RawMessage, method string, params json.RawMessage) {
	var p struct {
		SessionID string `json:"sessionId"`
		ConfigID  string `json:"configId"`
		Value     string `json:"value"`
		ModeID    string `json:"modeId"`
	}
	_ = json.Unmarshal(params, &p)
	switch method {
	case "initialize":
		s.answer(id, map[string]any{"protocolVersion": 1, "agentInfo": map[string]any{"name": "Antigravity ACP Server", "version": s.script.Version},
			"agentCapabilities": map[string]any{"loadSession": true, "sessionCapabilities": map[string]any{"resume": map[string]any{}, "load": map[string]any{}}}}, nil)
	case "session/new":
		if s.script.RequireSignIn {
			if _, err := os.Stat(filepath.Join(s.dir, filepath.FromSlash(tokenFile))); err != nil {
				s.answer(id, nil, &RPCError{Code: -32000, Message: "Authentication required"})
				return
			}
		}
		if s.script.NewError != nil {
			s.answer(id, nil, s.script.NewError)
			return
		}
		s.answer(id, s.open(s.script.SessionID), nil)
	case "session/resume":
		if s.script.ResumeError != nil {
			s.answer(id, nil, s.script.ResumeError)
			return
		}
		s.answer(id, s.open(p.SessionID), nil)
	case "session/load":
		if s.script.LoadError != nil {
			s.answer(id, nil, s.script.LoadError)
			return
		}
		// History replays before the answer.
		s.send(map[string]any{"method": "session/update", "params": map[string]any{"sessionId": p.SessionID, "update": Text("an earlier turn's reply")}})
		s.answer(id, s.open(p.SessionID), nil)
	case "session/set_mode":
		s.current["mode"] = p.ModeID
		s.answer(id, map[string]any{}, nil)
	case "session/set_config_option":
		s.current[p.ConfigID] = p.Value
		s.answer(id, map[string]any{"configOptions": s.configOptions()}, nil)
	case "session/prompt":
		updates := s.script.Updates
		if s.script.Reply != "" {
			updates = append(updates, Text(s.script.Reply))
		}
		for _, update := range updates {
			s.send(map[string]any{"method": "session/update", "params": map[string]any{"sessionId": s.session, "update": update}})
		}
		switch {
		case s.script.PromptError != nil:
			s.answer(id, nil, s.script.PromptError)
		case s.script.HoldPrompt:
			s.held = id
		default:
			s.answer(id, map[string]any{"stopReason": s.script.StopReason, "usage": map[string]any{"inputTokens": 9452, "outputTokens": 28, "totalTokens": 9480}}, nil)
		}
	case "session/cancel":
		if s.held != nil {
			s.answer(s.held, map[string]any{"stopReason": "cancelled"}, nil)
			s.held = nil
		}
	default:
		if id != nil {
			s.answer(id, nil, &RPCError{Code: -32601, Message: "Method not found"})
		}
	}
}
