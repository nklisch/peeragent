package gemini

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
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
	// relayed by the caller: one line, read once the link is out. The code,
	// or the whole address of the page Google lands on, is taken trimmed.
	// Typed on a terminal, it shows while it is pasted and is erased once
	// Enter sends it.
	Code io.Reader
	// Output receives peeragent's own words during the sign-in. agy's own
	// output is never shown: it can carry the code or a credential.
	Output io.Writer
	// OnLink is called once with Google's sign-in link.
	OnLink func(link string)
	// CodeWait bounds the wait for a code once the link is out; zero is
	// DefaultCodeWait.
	CodeWait time.Duration
}

// DefaultCodeWait is how long a sign-in waits for its code. Google's codes
// expire within minutes, so a longer wait would only hold agy open.
const DefaultCodeWait = 10 * time.Minute

// exchangeWait bounds agy's exchange of a code with Google: an agy that
// neither finishes nor refuses by then is stopped.
var exchangeWait = 2 * time.Minute

var (
	// ErrCodeRefused is a code Google would not exchange.
	ErrCodeRefused = errors.New("Google refused that code; it may have expired or been used already")
	// ErrNoCode is a sign-in that got no code: none in time, or the input
	// ended first.
	ErrNoCode = errors.New("no code arrived")
)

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
// the code reaches it through a pipe. agy runs in a group of its own, stopped
// by its own handle when Google refuses the code (ErrCodeRefused), when no
// code comes within CodeWait (ErrNoCode), or when ctx ends.
func Login(ctx context.Context, opts LoginOptions) (string, error) {
	path, err := lookPath("agy")
	if err != nil {
		return "", errors.New("Antigravity CLI not found in PATH")
	}
	// Cancellation is Login's own: it stops agy's whole group.
	cmd, err := executil.CommandContext(context.Background(), path, []string{"acp", "--gemini-dir", opts.GeminiDir, "--app-data-dir", AppDataDir, "--login"})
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
	defer stdin.Close()
	watch := &linkWatcher{onLink: opts.OnLink, linked: make(chan struct{}), refusal: make(chan struct{})}
	stdout, stderr := &loginStream{watch: watch}, &loginStream{watch: watch}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	cmd.WaitDelay = 5 * time.Second
	group, err := executil.StartOwned(cmd)
	if err != nil {
		return "", fmt.Errorf("Antigravity sign-in: %w", err)
	}
	codeWait := opts.CodeWait
	if codeWait <= 0 {
		codeWait = DefaultCodeWait
	}
	type typed struct {
		code string
		err  error
	}
	codes := make(chan typed, 1)
	go func() {
		select {
		case <-watch.linked:
		case <-group.Exited():
			return
		}
		code, err := readCode(opts.Code, opts.Output)
		codes <- typed{code, err}
	}()
	var failure error
	stop := func(why error) {
		if failure == nil {
			failure = why
		}
		_ = group.Stop()
	}
	linked, refusal, done := watch.linked, watch.refusal, ctx.Done()
	var bound *time.Timer
	var expired <-chan time.Time
	defer func() {
		if bound != nil {
			bound.Stop()
		}
	}()
	setBound := func(d time.Duration) {
		if bound != nil {
			bound.Stop()
		}
		bound = time.NewTimer(d)
		expired = bound.C
	}
	exited, codeSent := false, false
	for !exited {
		select {
		case <-linked:
			linked = nil
			setBound(codeWait)
		case got := <-codes:
			if got.err != nil {
				stop(fmt.Errorf("%w: the input ended before a code was pasted", ErrNoCode))
				continue
			}
			if _, err := io.WriteString(stdin, got.code+"\n"); err != nil {
				continue
			}
			codeSent = true
			setBound(exchangeWait)
		case <-refusal:
			refusal = nil
			stop(ErrCodeRefused)
		case <-expired:
			expired = nil
			if codeSent {
				stop(errors.New("Antigravity did not finish the sign-in after the code arrived; it was stopped"))
			} else {
				stop(fmt.Errorf("%w within %s; the sign-in stopped", ErrNoCode, roundedWait(codeWait)))
			}
		case <-done:
			done = nil
			stop(ctx.Err())
		case <-group.Exited():
			exited = true
		}
	}
	err = group.Reap()
	watch.mu.Lock()
	defer watch.mu.Unlock()
	stdout.flush()
	stderr.flush()
	switch {
	case failure != nil:
		return "", failure
	case watch.refused:
		return "", ErrCodeRefused
	case err != nil:
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return "", fmt.Errorf("Antigravity did not finish the sign-in (exit %d)", exit.ExitCode())
		}
		return "", fmt.Errorf("Antigravity sign-in: %w", err)
	}
	return watch.email, nil
}

func roundedWait(d time.Duration) string {
	if d >= time.Minute && d%time.Minute == 0 {
		return fmt.Sprintf("%d minutes", d/time.Minute)
	}
	return d.String()
}

// longestCode bounds a pasted line: a code, or the address Google lands on.
const longestCode = 8 * 1024

// readCode reads one line, the code, from r, a byte at a time so nothing
// past it is taken from r. It is the code or the full address Google landed
// on, trimmed of the spaces and newlines a copy carries. Typed on a terminal
// it shows while it is pasted, and is erased from out once Enter sends it,
// where the terminal can.
func readCode(r io.Reader, out io.Writer) (string, error) {
	if r == nil {
		return "", io.EOF
	}
	var line []byte
	one := make([]byte, 1)
	for {
		n, err := r.Read(one)
		if n == 1 {
			if one[0] == '\n' {
				break
			}
			if len(line) < longestCode {
				line = append(line, one[0])
			}
		}
		if err != nil {
			if len(bytes.TrimSpace(line)) == 0 {
				return "", err
			}
			break
		}
	}
	code := strings.TrimSpace(string(line))
	if code == "" {
		return readCode(r, out)
	}
	if out != nil {
		if in, ok := r.(*os.File); ok && isTerminal(in) {
			if term, ok := out.(*os.File); ok {
				eraseTyped(term, len(line))
			}
		}
		fmt.Fprintln(out, "Got the code; signing in…")
	}
	return code, nil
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
	onLink  func(string)
	linked  chan struct{}
	refusal chan struct{}

	mu      sync.Mutex
	seen    bool
	email   string
	refused bool
}

// refusedLine says agy reported Google refusing the code: agy 1.5.21 prints
// "couldn't log in: token exchange failed: oauth2: "invalid_grant" ..." and
// keeps running.
func refusedLine(line string) bool {
	lower := strings.ToLower(line)
	return strings.Contains(lower, "couldn't log in") || strings.Contains(lower, "could not log in") ||
		strings.Contains(lower, "token exchange failed") || strings.Contains(lower, "invalid_grant")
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
	if !w.refused && refusedLine(line) {
		w.refused = true
		close(w.refusal)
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
	return ProbeWith(ctx, geminiDir, nil)
}

// ProbeWith is Probe that, once the session is open, calls during with a
// reader of agy's usage before agy is stopped; it reads on the probe's own
// session, where no turn runs.
func ProbeWith(ctx context.Context, geminiDir string, during func(ctx context.Context, read ReadUsage)) Outcome {
	path, err := lookPath("agy")
	if err != nil {
		return Outcome{Kind: KindFailed, Cause: CauseMissingCLI, Message: "Antigravity CLI not found in PATH"}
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
		return Outcome{Kind: KindFailed, Cause: CauseStartFailed, Message: err.Error()}
	}
	usage := newUsageAsker(geminiDir)
	conn := connect(proc, func(params json.RawMessage) { usage.update(params) }, answerRequest)
	usage.conn = conn
	outcome := probe(ctx, conn, geminiDir, usage)
	if outcome.Kind == KindSuccess && during != nil {
		during(ctx, usage.read)
	}
	_, _ = proc.Finish(ctx, 5*time.Second)
	if outcome.Kind == KindFailed && outcome.Message == "" {
		outcome = classifyDiagnostic(turnEvidence{}, strings.TrimSpace(proc.Stderr()), time.Now())
	}
	return outcome
}

func probe(ctx context.Context, conn *acpConn, cwd string, usage *usageAsker) Outcome {
	var init initializeResult
	err := conn.call(ctx, "initialize", initializeParams, &init, limits.setupQuiet)
	var session sessionResult
	if err == nil {
		if refused := versionRefusal(init.AgentInfo.Version); refused != nil {
			return *refused
		}
		err = conn.call(ctx, "session/new", map[string]any{"cwd": cwd, "mcpServers": []any{}}, &session, limits.setupQuiet)
	}
	if err == nil {
		usage.useSession(session.SessionID)
		usage.initialized(init.AgentInfo.Version)
		return Outcome{Kind: KindSuccess, Message: "signed in"}
	}
	var rerr *rpcError
	var silent *silentError
	switch {
	case errors.As(err, &rerr):
		return classify(turnEvidence{RPCError: rerr}, time.Now())
	case errors.As(err, &silent):
		return Outcome{Kind: KindFailed, Cause: CauseStartupTimeout, Message: silent.Error()}
	case errors.Is(err, context.DeadlineExceeded):
		return Outcome{Kind: KindFailed, Cause: CauseStartupTimeout, Message: "Antigravity timed out while starting"}
	}
	return Outcome{Kind: KindFailed}
}
