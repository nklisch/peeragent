// Package fakeagy is a scripted stand-in for `agy acp`: a copy of a test
// binary named agy serves ACP over its standard streams as a per-test script
// says, and records what it was sent. Its offers follow a signed-in agy 1.5.21.
package fakeagy

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
)

const (
	// ScriptEnv names the JSON script file; RecordEnv the JSON-lines record.
	ScriptEnv = "PEERAGENT_FAKE_AGY_SCRIPT"
	RecordEnv = "PEERAGENT_FAKE_AGY_RECORD"
	// RemoveBeforeFinalEnv names a folder every fake target removes just
	// before its final message, as a job that removes its own worktree does.
	RemoveBeforeFinalEnv = "PEERAGENT_FAKE_REMOVE_BEFORE_FINAL"
	// childEnv makes the fake a child agy started: it sleeps.
	childEnv = "PEERAGENT_FAKE_AGY_CHILD"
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
	// Stop ends the turn as agy 1.5.21 ends a failed one: after the updates,
	// one agent message "\n⚠ <Stop>\n", the executor error in the log
	// (StopLog, else Stop), and end_turn with no usage. SplitStop streams
	// that message a few bytes a chunk.
	Stop      string `json:"stop,omitempty"`
	StopLog   string `json:"stop_log,omitempty"`
	SplitStop bool   `json:"split_stop,omitempty"`
	// Stderr is written to stderr at start.
	Stderr string `json:"stderr,omitempty"`
	// Child starts a process in agy's group at the prompt, which sleeps; it
	// holds agy's stdout when ChildHoldsOutput. Its PID is recorded.
	Child            bool `json:"child,omitempty"`
	ChildHoldsOutput bool `json:"child_holds_output,omitempty"`
	// CrashInTurn exits at the prompt without answering it.
	CrashInTurn bool `json:"crash_in_turn,omitempty"`
	// DeafAfter stops answering anything once that method is handled, and
	// StopReadingAfter stops reading stdin; either way the fake stays alive
	// until it is stopped.
	DeafAfter        string `json:"deaf_after,omitempty"`
	StopReadingAfter string `json:"stop_reading_after,omitempty"`
	// PromptDelayMS keeps the prompt open this long, silently, before the
	// turn's updates and answer.
	PromptDelayMS int `json:"prompt_delay_ms,omitempty"`
	// EarlyRequest asks the client a permission before reading anything.
	EarlyRequest bool `json:"early_request,omitempty"`
	// Shell runs in agy's folder at the prompt, before the turn's updates, as
	// an agent's command would (sh -c).
	Shell string `json:"shell,omitempty"`
	// LoginEmail is the Google account a --login names in its log, as agy
	// 1.5.21 does ("applyAuthResult: email=...").
	LoginEmail string `json:"login_email,omitempty"`
	// QuotaSummary is the JSON body served on 127.0.0.1 for agy's language
	// server quota summary RPC while this fake agy runs.
	QuotaSummary string `json:"quota_summary,omitempty"`
	// QuotaStatus overrides the HTTP status code served for RetrieveUserQuotaSummary (default 200).
	QuotaStatus int `json:"quota_status,omitempty"`
	// QuotaRetryAfter sets the Retry-After header when QuotaStatus is non-200.
	QuotaRetryAfter string `json:"quota_retry_after,omitempty"`
	// QuotaGateFile, if present on disk, blocks RetrieveUserQuotaSummary until removed
	// (writing QuotaStartedFile when entered).
	QuotaGateFile    string `json:"quota_gate_file,omitempty"`
	QuotaStartedFile string `json:"quota_started_file,omitempty"`
	// QuotaFailFile, if present on disk when RetrieveUserQuotaSummary is called, returns HTTP 500.
	QuotaFailFile string `json:"quota_fail_file,omitempty"`
}

// LoginSentinel is a credential the fake's --login prints, which nobody may
// see.
const LoginSentinel = "ya29.FAKESENTINELcredential0123456789"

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
	// ChildPID is a child the fake started; Answer is the client's answer to
	// the fake's own request.
	ChildPID int             `json:"child_pid,omitempty"`
	Answer   json.RawMessage `json:"answer,omitempty"`
	// APIKey and AutoUpdateOff are the start's GEMINI_API_KEY and
	// AGY_CLI_DISABLE_AUTO_UPDATE.
	APIKey        string `json:"api_key,omitempty"`
	AutoUpdateOff string `json:"auto_update_off,omitempty"`
}

// Text is an agent_message_chunk update.
func Text(text string) map[string]any {
	return map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": text}}
}

// Tool is a tool_call update. As in ACP, its content is an array: here the
// diff of a file edit.
func Tool(title string) map[string]any {
	return map[string]any{"sessionUpdate": "tool_call", "toolCallId": "call-" + title, "title": title, "kind": "edit", "status": "in_progress",
		"content": []map[string]any{{"type": "diff", "path": "/work/" + title, "oldText": "before", "newText": "after"}}}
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
	if os.Getenv(childEnv) == "1" {
		time.Sleep(time.Minute)
		return
	}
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
	if script.QuotaSummary != "" || script.QuotaStatus != 0 {
		if ln, err := net.Listen("tcp", "127.0.0.1:0"); err == nil {
			defer ln.Close()
			body := script.QuotaSummary
			status := script.QuotaStatus
			retryAfter := script.QuotaRetryAfter
			gateFile := script.QuotaGateFile
			startedFile := script.QuotaStartedFile
			failFile := script.QuotaFailFile
			go func() {
				_ = http.Serve(ln, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path != "/exa.language_server_pb.LanguageServerService/RetrieveUserQuotaSummary" {
						http.NotFound(w, r)
						return
					}
					if gateFile != "" {
						if _, err := os.Stat(gateFile); err == nil {
							if startedFile != "" {
								_ = os.WriteFile(startedFile, []byte("1"), 0o600)
							}
							for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
								if _, err := os.Stat(gateFile); os.IsNotExist(err) {
									break
								}
								if r.Context().Err() != nil {
									return
								}
							}
						}
					}
					if failFile != "" {
						if _, err := os.Stat(failFile); err == nil {
							w.WriteHeader(http.StatusInternalServerError)
							return
						}
					}
					if status != 0 && status != http.StatusOK {
						if retryAfter != "" {
							w.Header().Set("Retry-After", retryAfter)
						}
						w.WriteHeader(status)
						_, _ = w.Write([]byte(body))
						return
					}
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(body))
				}))
			}()
		}
	}
	s := &server{script: script, dir: dir, out: bufio.NewWriter(os.Stdout), current: map[string]string{"model": "gemini-4-neon", "thought_level": "high", "mode": "default"}}
	s.record(startEntry())
	for i, arg := range os.Args {
		if arg == "--log-file" && i+1 < len(os.Args) {
			s.logPath = os.Args[i+1]
			if script.Log != "" {
				_ = os.WriteFile(s.logPath, []byte(script.Log), 0o600)
			}
		}
	}
	if script.Stderr != "" {
		fmt.Fprint(os.Stderr, script.Stderr)
	}
	if script.EarlyRequest {
		s.send(map[string]any{"id": "early-1", "method": "session/request_permission", "params": map[string]any{
			"toolCall": map[string]any{"toolCallId": "call-early"},
			"options":  []map[string]any{{"optionId": "reject", "kind": "reject_once"}, {"optionId": "allow", "kind": "allow_once"}},
		}})
	}
	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 1024*1024), 64*1024*1024)
	for scanner.Scan() {
		var msg struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
			Result json.RawMessage `json:"result"`
		}
		if json.Unmarshal(scanner.Bytes(), &msg) != nil {
			continue
		}
		if msg.Method == "" {
			if len(msg.Result) > 0 {
				s.record(Entry{Answer: msg.Result})
			}
			continue
		}
		s.record(Entry{Method: msg.Method, Params: msg.Params})
		if s.deaf {
			continue
		}
		s.handle(msg.ID, msg.Method, msg.Params)
		if msg.Method == script.DeafAfter {
			s.deaf = true
		}
		if msg.Method == script.StopReadingAfter {
			time.Sleep(time.Hour)
		}
	}
	if s.deaf {
		// A wedged agy does not notice its input ending either.
		time.Sleep(time.Hour)
	}
}

// startChild starts a sleeping process in the fake's group, as an agent's
// background command would be.
func (s *server) startChild() {
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), childEnv+"=1")
	if s.script.ChildHoldsOutput {
		cmd.Stdout = os.Stdout
	}
	if cmd.Start() == nil {
		s.record(Entry{ChildPID: cmd.Process.Pid})
	}
}

// stopTurn ends the turn as agy 1.5.21 ends a failed one.
func (s *server) stopTurn(id json.RawMessage) {
	message := "\n⚠ " + s.script.Stop + "\n"
	chunks := []string{message}
	if s.script.SplitStop {
		chunks = nil
		for len(message) > 0 {
			n := min(5, len(message))
			for n < len(message) && !utf8.RuneStart(message[n]) {
				n++
			}
			chunks, message = append(chunks, message[:n]), message[n:]
		}
	}
	for _, chunk := range chunks {
		s.update(Text(chunk))
	}
	logged := s.script.StopLog
	if logged == "" {
		logged = s.script.Stop
	}
	if s.logPath != "" {
		if file, err := os.OpenFile(s.logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600); err == nil {
			fmt.Fprintf(file, "E1201 20:16:24.199808     416 errorreport.go:282] agent executor error: generating and executing: %s\n", logged)
			_ = file.Close()
		}
	}
	s.answer(id, map[string]any{"stopReason": "end_turn"}, nil)
}

func (s *server) update(update map[string]any) {
	s.send(map[string]any{"method": "session/update", "params": map[string]any{"sessionId": s.session, "update": update}})
}

func startEntry() Entry {
	return Entry{PID: os.Getpid(), Args: os.Args[1:], JobID: os.Getenv("PEERAGENT_JOB_ID"), SSHConnection: os.Getenv("SSH_CONNECTION"), Display: os.Getenv("DISPLAY"),
		APIKey: os.Getenv("GEMINI_API_KEY"), AutoUpdateOff: os.Getenv("AGY_CLI_DISABLE_AUTO_UPDATE")}
}

// login is `agy acp --login`: it prints Google's link and agy's own prompt,
// waits for the code (or the address Google landed on, whose code it takes)
// on stdin, and keeps a sign-in in the folder when the code is right. A code
// Google would refuse is reported with agy's own line, and, like agy, the
// fake then keeps running.
func login(script Script, dir string) {
	(&server{}).record(startEntry())
	fmt.Println("Open this link in a browser to log in with Google: " + LoginLink)
	fmt.Print("Then paste the authorization code, or the full URL of the page you land on, and press Enter: ")
	code, _ := bufio.NewReader(os.Stdin).ReadString('\n')
	code = strings.TrimSpace(code)
	// What a careless agy might print: the code it read, and a credential.
	fmt.Println("Received code " + code)
	fmt.Fprintln(os.Stderr, "access_token: "+LoginSentinel)
	if landed, err := url.Parse(code); err == nil && landed.Scheme == "https" {
		code = landed.Query().Get("code")
	}
	if code == "" || script.LoginCode != "" && code != script.LoginCode {
		fmt.Fprintln(os.Stderr, `couldn't log in: token exchange failed: oauth2: "invalid_grant" "Bad Request"`)
		time.Sleep(time.Hour)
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
	logPath string
	deaf    bool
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
		if s.script.Shell != "" {
			cmd := exec.Command("sh", "-c", s.script.Shell)
			cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
			_ = cmd.Run()
		}
		if s.script.Child {
			s.startChild()
		}
		if s.script.CrashInTurn {
			os.Exit(3)
		}
		if s.script.PromptDelayMS > 0 {
			// Like agy, keep answering other requests while the turn runs.
			go func() {
				time.Sleep(time.Duration(s.script.PromptDelayMS) * time.Millisecond)
				s.turn(id)
			}()
			return
		}
		s.turn(id)
	case "session/cancel":
		if held := s.takeHeld(); held != nil {
			s.answer(held, map[string]any{"stopReason": "cancelled"}, nil)
		}
	default:
		if id != nil {
			s.answer(id, nil, &RPCError{Code: -32601, Message: "Method not found"})
		}
	}
}

// RemoveWorktree removes dir as a job removing its own worktree does. The
// worker may be taking a job lock in it at that moment, which can leave the
// removal "directory not empty"; like an agent, it tries again.
func RemoveWorktree(dir string) {
	for attempt := 0; attempt < 20; attempt++ {
		if err := os.RemoveAll(dir); err == nil {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// turn streams the prompt's updates and answers it.
func (s *server) turn(id json.RawMessage) {
	// A job that removes its own worktree does so before its final words.
	if dir := os.Getenv(RemoveBeforeFinalEnv); dir != "" {
		RemoveWorktree(dir)
	}
	updates := s.script.Updates
	if s.script.Reply != "" {
		updates = append(updates, Text(s.script.Reply))
	}
	for _, update := range updates {
		s.update(update)
	}
	switch {
	case s.script.Stop != "":
		s.stopTurn(id)
	case s.script.PromptError != nil:
		s.answer(id, nil, s.script.PromptError)
	case s.script.HoldPrompt:
		s.mu.Lock()
		s.held = id
		s.mu.Unlock()
	default:
		s.answer(id, map[string]any{"stopReason": s.script.StopReason, "usage": map[string]any{"inputTokens": 9452, "outputTokens": 28, "totalTokens": 9480}}, nil)
	}
}

func (s *server) takeHeld() json.RawMessage {
	s.mu.Lock()
	defer s.mu.Unlock()
	held := s.held
	s.held = nil
	return held
}
