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
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/nklisch/peeragent/internal/executil"
)

// LoginOptions signs an account folder in with agy's own code-paste flow.
type LoginOptions struct {
	GeminiDir string
	// Code is where the code Google's page shows is read from, typed or
	// relayed by the caller: one line, read once the link is out, without
	// echo when it is a terminal.
	Code io.Reader
	// Output receives peeragent's own words during the sign-in. agy's own
	// output is never shown: it can carry the code or a credential.
	Output io.Writer
	// OnLink is called once with Google's sign-in link.
	OnLink func(link string)
}

// signInLink finds Google's sign-in page in agy's output; trailing
// punctuation is no part of it.
var signInLink = regexp.MustCompile(`https://accounts\.google\.com/[^\s"'<>\x00-\x1f\x7f]+`)

// loginRemoved are dropped from agy's environment for sign-in: without a
// display agy prints the link instead of opening a browser on its own, and an
// API key in the environment would take precedence over the Google sign-in.
var loginRemoved = append([]string{"DISPLAY", "WAYLAND_DISPLAY", "BROWSER"}, AccountEnvRemoved...)

// Login runs `agy acp --login` on an account folder: agy prints a Google
// link, waits for the code that page shows, and keeps the sign-in in the
// folder. It returns nil when agy finished the sign-in, with the account's
// email when agy's output named it. agy never holds the caller's terminal:
// the code reaches it through a pipe.
func Login(ctx context.Context, opts LoginOptions) (string, error) {
	path, err := lookPath("agy")
	if err != nil {
		return "", errors.New("Antigravity CLI not found in PATH")
	}
	cmd, err := executil.CommandContext(ctx, path, []string{"acp", "--gemini-dir", opts.GeminiDir, "--app-data-dir", AppDataDir, "--login"})
	if err != nil {
		return "", fmt.Errorf("Antigravity sign-in: %w", err)
	}
	cmd.Dir = opts.GeminiDir
	var env []string
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		if !slices.ContainsFunc(loginRemoved, func(removed string) bool { return strings.EqualFold(name, removed) }) {
			env = append(env, entry)
		}
	}
	cmd.Env = append(env, AccountEnv...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return "", err
	}
	watch := &linkWatcher{onLink: opts.OnLink, linked: make(chan struct{})}
	stdout, stderr := &loginStream{watch: watch}, &loginStream{watch: watch}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	cmd.WaitDelay = 5 * time.Second
	if err := cmd.Start(); err != nil {
		return "", fmt.Errorf("Antigravity sign-in: %w", err)
	}
	exited := make(chan struct{})
	go func() {
		defer stdin.Close()
		select {
		case <-watch.linked:
		case <-exited:
			return
		}
		code, err := readCode(opts.Code, opts.Output)
		if err == nil {
			_, _ = io.WriteString(stdin, code+"\n")
		}
	}()
	err = cmd.Wait()
	close(exited)
	watch.mu.Lock()
	defer watch.mu.Unlock()
	stdout.flush()
	stderr.flush()
	if err != nil {
		var exit *exec.ExitError
		said := ""
		if watch.refused {
			said = "; agy did not accept the code"
		}
		if errors.As(err, &exit) {
			return "", fmt.Errorf("Antigravity did not finish the sign-in (exit %d)%s", exit.ExitCode(), said)
		}
		return "", fmt.Errorf("Antigravity sign-in: %w", err)
	}
	return watch.email, nil
}

// readCode reads one line, the code, from r: with echo off when r is a
// terminal, so the code never shows.
func readCode(r io.Reader, out io.Writer) (string, error) {
	if r == nil {
		return "", io.EOF
	}
	if file, ok := r.(*os.File); ok {
		if restore, quiet := withoutEcho(file); quiet {
			defer func() {
				restore()
				if out != nil {
					// The Enter that ended the code was not echoed either.
					fmt.Fprintln(out)
				}
			}()
		}
	}
	line, err := bufio.NewReader(r).ReadString('\n')
	if err != nil && line == "" {
		return "", err
	}
	return strings.TrimSpace(line), nil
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

// linkWatcher reads agy's output for Google's sign-in link and the account
// it signed in as, and shows none of it.
type linkWatcher struct {
	onLink func(string)
	linked chan struct{}

	mu      sync.Mutex
	seen    bool
	email   string
	refused bool
}

// loginStream is one of agy's output streams, with a line of its own.
type loginStream struct {
	watch *linkWatcher
	line  []byte
}

func (s *loginStream) Write(p []byte) (int, error) {
	s.watch.mu.Lock()
	defer s.watch.mu.Unlock()
	s.line = append(s.line, p...)
	for {
		i := bytes.IndexByte(s.line, '\n')
		if i < 0 {
			break
		}
		s.watch.check(string(s.line[:i]))
		s.line = s.line[i+1:]
	}
	if len(s.line) > 64*1024 {
		s.watch.check(string(s.line))
		s.line = s.line[:0]
	}
	return len(p), nil
}

// flush reads a last line agy left unended; the caller holds watch.mu.
func (s *loginStream) flush() {
	if len(s.line) > 0 {
		s.watch.check(string(s.line))
		s.line = nil
	}
}

func (w *linkWatcher) check(line string) {
	if email := signedInEmail(line); email != "" {
		w.email = email
	}
	lower := strings.ToLower(line)
	if strings.Contains(lower, "invalid") && strings.Contains(lower, "code") || strings.Contains(lower, "failed to authenticate") {
		w.refused = true
	}
	if w.seen {
		return
	}
	link := strings.TrimRight(signInLink.FindString(line), ".,;:)]}")
	if link == "" {
		return
	}
	if parsed, err := url.Parse(link); err != nil || parsed.Scheme != "https" || parsed.Host != "accounts.google.com" || parsed.User != nil {
		return
	}
	w.seen = true
	if w.onLink != nil {
		w.onLink(link)
	}
	close(w.linked)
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
	proc, err := executil.StartInteractive(ctx, executil.InteractiveOptions{
		Name:       path,
		Args:       args,
		CWD:        geminiDir,
		Env:        AccountEnv,
		EnvRemoved: AccountEnvRemoved,
	})
	if err != nil {
		return Outcome{Kind: KindFailed, Message: err.Error()}
	}
	conn := connect(proc, nil, answerRequest)
	outcome := probe(ctx, conn, geminiDir)
	_, _ = proc.Finish(ctx, 5*time.Second)
	if outcome.Kind == KindFailed && outcome.Message == "" {
		outcome = classifyDiagnostic(turnEvidence{}, strings.TrimSpace(proc.Stderr()), time.Now())
	}
	return outcome
}

func probe(ctx context.Context, conn *acpConn, cwd string) Outcome {
	var init initializeResult
	err := conn.call(ctx, "initialize", initializeParams, &init, limits.setupQuiet)
	if err == nil {
		if refused := versionRefusal(init.AgentInfo.Version); refused != nil {
			return *refused
		}
		var session sessionResult
		err = conn.call(ctx, "session/new", map[string]any{"cwd": cwd, "mcpServers": []any{}}, &session, limits.setupQuiet)
	}
	if err == nil {
		return Outcome{Kind: KindSuccess, Message: "signed in"}
	}
	var rerr *rpcError
	var silent *silentError
	switch {
	case errors.As(err, &rerr):
		return classify(turnEvidence{RPCError: rerr}, time.Now())
	case errors.As(err, &silent):
		return Outcome{Kind: KindFailed, Message: silent.Error()}
	}
	return Outcome{Kind: KindFailed}
}
