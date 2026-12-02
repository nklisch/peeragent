package gemini

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/nklisch/peeragent/internal/executil"
	"github.com/nklisch/peeragent/internal/version"
)

// LoginOptions signs an account folder in with agy's own code-paste flow.
type LoginOptions struct {
	GeminiDir string
	// Code is agy's standard input: the code Google's page shows, typed or
	// relayed by the caller.
	Code io.Reader
	// Output receives agy's own words as it prints them.
	Output io.Writer
	// OnLink is called once with Google's sign-in link.
	OnLink func(link string)
}

// signInLink finds Google's sign-in page in agy's output.
var signInLink = regexp.MustCompile(`https://accounts\.google\.com/[^\s"'<>]+`)

// loginRemoved are dropped from agy's environment for sign-in: without a
// display agy prints the link instead of opening a browser on its own, and an
// API key in the environment would take precedence over the Google sign-in.
var loginRemoved = map[string]bool{
	"DISPLAY": true, "WAYLAND_DISPLAY": true, "BROWSER": true,
	"GEMINI_API_KEY": true, "GOOGLE_API_KEY": true, "GOOGLE_APPLICATION_CREDENTIALS": true,
}

// Login runs `agy acp --login` on an account folder: agy prints a Google
// link, waits for the code that page shows, and keeps the sign-in in the
// folder. It returns nil when agy finished the sign-in, with the account's
// email when agy's output named it.
func Login(ctx context.Context, opts LoginOptions) (string, error) {
	path, err := lookPath("agy")
	if err != nil {
		return "", errors.New("Antigravity CLI not found in PATH")
	}
	cmd := exec.CommandContext(ctx, path, "acp", "--gemini-dir", opts.GeminiDir, "--app-data-dir", AppDataDir, "--login")
	cmd.Dir = opts.GeminiDir
	var env []string
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		if !loginRemoved[strings.ToUpper(name)] {
			env = append(env, entry)
		}
	}
	cmd.Env = append(append(env, AccountEnv...), "AGY_CLI_DISABLE_AUTO_UPDATE=true")
	cmd.Stdin = opts.Code
	watch := &linkWatcher{out: opts.Output, onLink: opts.OnLink}
	cmd.Stdout, cmd.Stderr = watch, watch
	cmd.WaitDelay = 5 * time.Second
	if err := cmd.Run(); err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return "", fmt.Errorf("Antigravity did not finish the sign-in (exit %d)", exit.ExitCode())
		}
		return "", fmt.Errorf("Antigravity sign-in: %w", err)
	}
	watch.mu.Lock()
	defer watch.mu.Unlock()
	watch.check(string(watch.line))
	return watch.email, nil
}

// agy names the Google account it signed in as in its log ("applyAuthResult:
// email=..., authMethod=...", "OAuth: authenticated successfully as ...").
var (
	signedInAs   = regexp.MustCompile(`(?:applyAuthResult: email=|authenticated successfully as )([^\s,;"']+)`)
	emailAddress = regexp.MustCompile(`^[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,}$`)
)

// signedInEmail is the account agy says it signed in as on line, or "".
func signedInEmail(line string) string {
	match := signedInAs.FindStringSubmatch(line)
	if match == nil {
		return ""
	}
	email := strings.ToLower(strings.TrimRight(match[1], "."))
	if !emailAddress.MatchString(email) {
		return ""
	}
	return email
}

// AccountEmail reads which Google account an account folder is signed in as
// from agy's own logs beneath it (antigravity-acp/log), newest first. It reads
// only agy's logs, never the credential, and returns "" when none says.
func AccountEmail(geminiDir string) string {
	dir := filepath.Join(geminiDir, AppDataDir, "log")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	type logFile struct {
		path     string
		modified time.Time
	}
	var logs []logFile
	for _, entry := range entries {
		if info, err := entry.Info(); err == nil && info.Mode().IsRegular() && strings.HasSuffix(entry.Name(), ".log") {
			logs = append(logs, logFile{filepath.Join(dir, entry.Name()), info.ModTime()})
		}
	}
	sort.Slice(logs, func(i, j int) bool { return logs[i].modified.After(logs[j].modified) })
	for _, log := range logs {
		if email := logEmail(log.path); email != "" {
			return email
		}
	}
	return ""
}

// logEmail is the last account a log says agy signed in as.
func logEmail(path string) string {
	file, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer file.Close()
	var email string
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)
	for scanner.Scan() {
		if line := scanner.Text(); strings.Contains(line, "applyAuthResult") || strings.Contains(line, "authenticated successfully as") {
			if found := signedInEmail(line); found != "" {
				email = found
			}
		}
	}
	return email
}

// linkWatcher passes agy's output through as it arrives, and reports the
// first Google sign-in link among its lines.
type linkWatcher struct {
	out    io.Writer
	onLink func(string)

	mu    sync.Mutex
	line  []byte
	seen  bool
	email string
}

func (w *linkWatcher) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.out != nil {
		_, _ = w.out.Write(p)
	}
	w.line = append(w.line, p...)
	for {
		i := bytes.IndexByte(w.line, '\n')
		if i < 0 {
			break
		}
		w.check(string(w.line[:i]))
		w.line = w.line[i+1:]
	}
	if len(w.line) > 64*1024 {
		w.check(string(w.line))
		w.line = w.line[:0]
	}
	return len(p), nil
}

func (w *linkWatcher) check(line string) {
	if email := signedInEmail(line); email != "" {
		w.email = email
	}
	if w.seen || w.onLink == nil {
		return
	}
	link := signInLink.FindString(line)
	if link == "" {
		return
	}
	if parsed, err := url.Parse(link); err != nil || parsed.Scheme != "https" || parsed.Host != "accounts.google.com" {
		return
	}
	w.seen = true
	w.onLink(link)
}

// Probe starts agy on an account and opens a session without sending a
// prompt: it proves the sign-in without spending quota. The outcome is
// KindSuccess when agy opened the session.
func Probe(ctx context.Context, geminiDir string) Outcome {
	path, err := lookPath("agy")
	if err != nil {
		return Outcome{Kind: KindFailed, Message: "Antigravity CLI not found in PATH"}
	}
	// Its log stays beside agy's own, where AccountEmail reads which
	// account the folder is signed in as.
	logDir := filepath.Join(geminiDir, AppDataDir, "log")
	args := []string{"acp", "--gemini-dir", geminiDir, "--app-data-dir", AppDataDir}
	if os.MkdirAll(logDir, 0o700) == nil {
		args = append(args, "--log-file", filepath.Join(logDir, "peeragent-test.log"))
	}
	conn := &acpConn{onRequest: answerRequest}
	proc, err := executil.StartInteractive(ctx, executil.InteractiveOptions{
		Name:         path,
		Args:         args,
		CWD:          geminiDir,
		Env:          AccountEnv,
		OnStdoutLine: conn.handleLine,
	})
	if err != nil {
		return Outcome{Kind: KindFailed, Message: err.Error()}
	}
	conn.writeLine, conn.closed = proc.WriteLine, proc.OutputClosed()
	outcome := probe(ctx, conn, geminiDir)
	_, _ = proc.Finish(5 * time.Second)
	if outcome.Kind == KindFailed && outcome.Message == "" {
		outcome = classifyDiagnostic(turnEvidence{}, strings.TrimSpace(proc.Stderr()), time.Now())
	}
	return outcome
}

func probe(ctx context.Context, conn *acpConn, cwd string) Outcome {
	var init initializeResult
	err := conn.call(ctx, "initialize", map[string]any{
		"protocolVersion": 1,
		"clientInfo":      map[string]any{"name": "peeragent", "title": "peeragent", "version": version.Version},
		"clientCapabilities": map[string]any{
			"fs":       map[string]any{"readTextFile": false, "writeTextFile": false},
			"terminal": false,
		},
	}, &init)
	if err == nil {
		if refused := versionRefusal(init.AgentInfo.Version); refused != nil {
			return *refused
		}
		var session sessionResult
		err = conn.call(ctx, "session/new", map[string]any{"cwd": cwd, "mcpServers": []any{}}, &session)
	}
	if err == nil {
		return Outcome{Kind: KindSuccess, Message: "signed in"}
	}
	var rerr *rpcError
	if errors.As(err, &rerr) {
		return classify(turnEvidence{RPCError: rerr}, time.Now())
	}
	return Outcome{Kind: KindFailed}
}
