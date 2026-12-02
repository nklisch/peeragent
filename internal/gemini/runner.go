// Package gemini runs Gemini jobs (and the other models Antigravity serves)
// through agy's ACP server: one `agy acp` process an attempt, spoken to over
// its standard streams.
package gemini

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nklisch/peeragent/internal/executil"
	"github.com/nklisch/peeragent/internal/version"
)

type Result = executil.Result

type Options struct {
	KeepTerminalEnv bool
	CWD             string
	Prompt          string
	FullAccess      bool
	Effort          string
	Model           string
	Resume          string
	// GeminiDir and AppDataDir point agy at an account's folder. Empty keeps
	// agy's defaults: the desktop sign-in and ~/.gemini/antigravity-cli.
	GeminiDir  string
	AppDataDir string
	// Env is added to agy's environment, after the job's.
	Env []string
}

// Attempt is one run of `agy acp` on one account.
type Attempt struct {
	// Session is the conversation the attempt ran, once one existed.
	Session string
	Outcome Outcome
	// BeforeWork says the attempt streamed no tool call and no agent text
	// besides the error itself: the same prompt can start again elsewhere.
	BeforeWork bool
	// TurnStarted says the prompt reached a session.
	TurnStarted bool
	// Message is the final message on success, else the agent's last words.
	Message string
	// LogPath is agy's log of this attempt in the job folder, when there is one.
	LogPath string
}

// minimumVersion is the first agy whose ACP server keeps a prompt open until
// the turn's background work ends; before it, a turn could end while a command
// the agent awaited still ran, and closing agy would cut the job short.
var minimumVersion = [3]int{1, 5, 15}

const (
	// finishGrace is how long agy gets to shut down after its stdin closes,
	// saving the conversation, before its group is stopped.
	finishGrace = 30 * time.Second
	// cancelGrace is how long a cancelled prompt gets to answer. Cancellation
	// stops the worker 5 s after asking it to stop; this ends well inside that.
	cancelGrace = 2 * time.Second
)

var lookPath = exec.LookPath

// Exec runs one attempt and returns the job's execution result.
func Exec(ctx context.Context, opts Options) (Result, error) {
	_, result, err := RunAttempt(ctx, opts)
	return result, err
}

// RunAttempt runs the job's prompt once on agy's ACP server and classifies how
// it ended. The error is non-nil only when the attempt could not run or ctx
// was cancelled.
func RunAttempt(ctx context.Context, opts Options) (Attempt, Result, error) {
	path, err := lookPath("agy")
	if err != nil {
		attempt := Attempt{BeforeWork: true, Outcome: Outcome{Kind: KindFailed, Message: "Antigravity CLI not found in PATH"}}
		return attempt, Result{ExitCode: 127}, errors.New("Antigravity CLI not found in PATH")
	}
	logPath := claimLogPath(executil.JobDir(ctx))
	t := &turn{ctx: ctx}
	conn := &acpConn{onUpdate: t.update, onRequest: answerRequest}
	proc, err := executil.StartInteractive(ctx, executil.InteractiveOptions{
		Name:            path,
		Args:            buildArgs(opts, logPath),
		CWD:             opts.CWD,
		KeepTerminalEnv: opts.KeepTerminalEnv,
		Env:             opts.Env,
		OnStdoutLine:    conn.handleLine,
	})
	if err != nil {
		attempt := Attempt{BeforeWork: true, LogPath: logPath, Outcome: Outcome{Kind: KindFailed, Message: err.Error()}}
		return attempt, Result{ExitCode: 1, AgentLogPath: logPath}, err
	}
	conn.writeLine, conn.closed = proc.WriteLine, proc.OutputClosed()

	c := &conversation{ctx: ctx, conn: conn, opts: opts, turn: t}
	evidence, direct, runErr := c.run()
	evidence.LogPath, evidence.Model = logPath, opts.Model
	grace := finishGrace
	if runErr != nil {
		grace = 0
	} else if direct == nil {
		// A finished turn's message is the job's while agy shuts down; a
		// success never turns on stderr, which is complete only after.
		evidence.Stderr = proc.Stderr()
		if classify(evidence, time.Now()).Kind == KindSuccess {
			message := t.message()
			t.report(executil.Progress{Event: "result", AgentSession: c.session, Message: message, LastMessage: executil.MessagePreview(message), FinalReceived: true})
		}
	}
	exitCode, waitErr := proc.Finish(grace)
	stderr := proc.Stderr()

	attempt := Attempt{Session: c.session, TurnStarted: t.started(), LogPath: logPath, Message: t.message()}
	evidence.Stderr = stderr
	switch {
	case runErr != nil:
		attempt.Outcome = Outcome{Kind: KindInterrupted, Message: runErr.Error()}
	case direct != nil:
		attempt.Outcome = *direct
	default:
		attempt.Outcome = classify(evidence, time.Now())
	}
	attempt.BeforeWork = evidence.beforeWork()

	result := attempt.result(proc.Stdout(), stderr)
	if attempt.Outcome.Kind == KindFailed && exitCode > 0 {
		result.ExitCode = exitCode
	}
	if runErr == nil {
		runErr = t.progressError()
	}
	if runErr == nil && waitErr != nil {
		runErr = fmt.Errorf("stop Antigravity: %w", waitErr)
	}
	return attempt, result, runErr
}

func (a Attempt) result(stdout, stderr string) Result {
	r := Result{
		ExitCode:       1,
		Stdout:         a.Message,
		Stderr:         stderr,
		RawStdout:      stdout,
		RawStderr:      stderr,
		AgentSession:   a.Session,
		TurnStarted:    a.TurnStarted,
		AgentLogPath:   a.LogPath,
		FailureMessage: a.Outcome.Message,
	}
	switch a.Outcome.Kind {
	case KindSuccess:
		r.ExitCode, r.FinalMessage, r.FailureMessage = 0, a.Message, ""
	case KindQuota:
		r.UsageLimited = true
		r.UsageResetsIn = max(time.Until(a.Outcome.ResetsAt), time.Second)
	case KindSignIn, KindVerification:
		r.AuthRequired = true
	case KindBusy:
		r.CapacityExhausted = true
	case KindOutputLimit:
		r.OutputLimit = true
	case KindInterrupted:
		r.Interrupted = true
	}
	return r
}

func buildArgs(opts Options, logPath string) []string {
	args := []string{"acp"}
	if opts.GeminiDir != "" {
		args = append(args, "--gemini-dir", opts.GeminiDir)
	}
	if opts.AppDataDir != "" {
		args = append(args, "--app-data-dir", opts.AppDataDir)
	}
	if logPath != "" {
		args = append(args, "--log-file", logPath)
	}
	// Nobody answers tool prompts in a job, so agy auto-approves; its sandbox
	// still contains terminal commands unless the job has full access. agy's
	// sandbox covers terminal processes only: auto-approval also lets direct
	// file tools reach outside the workspace, so callers treat Gemini
	// delegation as a trusted local agent. agy applies these left to right and
	// --sandbox resets the approval mode, so it must come first.
	if !opts.FullAccess {
		args = append(args, "--sandbox")
	}
	return append(args, "--dangerously-skip-permissions", "--add-dir", opts.CWD)
}

// claimLogPath names this attempt's agy log in the job folder: the first
// agy-acp-N.log not yet taken.
func claimLogPath(dir string) string {
	if dir == "" {
		return ""
	}
	for n := 1; n <= 1000; n++ {
		path := filepath.Join(dir, fmt.Sprintf("agy-acp-%d.log", n))
		file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			_ = file.Close()
			return path
		}
		if !errors.Is(err, fs.ErrExist) {
			return ""
		}
	}
	return ""
}

// conversation drives one attempt's requests.
type conversation struct {
	ctx     context.Context
	conn    *acpConn
	opts    Options
	turn    *turn
	session string
}

type initializeResult struct {
	AgentInfo struct {
		Name    string `json:"name"`
		Version string `json:"version"`
	} `json:"agentInfo"`
}

type sessionResult struct {
	SessionID string `json:"sessionId"`
	Modes     *struct {
		AvailableModes []struct {
			ID string `json:"id"`
		} `json:"availableModes"`
	} `json:"modes"`
	ConfigOptions []configOption `json:"configOptions"`
}

// configOption is an ACP session config option of type select. Its values
// may be grouped.
type configOption struct {
	ID           string          `json:"id"`
	Category     string          `json:"category"`
	CurrentValue json.RawMessage `json:"currentValue"`
	Options      []configValue   `json:"options"`
}

type configValue struct {
	Value   string        `json:"value"`
	Name    string        `json:"name"`
	Options []configValue `json:"options"`
}

func (o configOption) values() []configValue {
	var out []configValue
	for _, value := range o.Options {
		if len(value.Options) > 0 {
			out = append(out, value.Options...)
		} else if value.Value != "" {
			out = append(out, value)
		}
	}
	return out
}

// match finds the offered value for want, by id or by name.
func (o configOption) match(want string) string {
	for _, value := range o.values() {
		if strings.EqualFold(value.Value, want) {
			return value.Value
		}
	}
	for _, value := range o.values() {
		if strings.EqualFold(value.Name, want) {
			return value.Value
		}
	}
	return ""
}

func (o configOption) current() string {
	var value string
	_ = json.Unmarshal(o.CurrentValue, &value)
	return value
}

func (o configOption) offered() string {
	var ids []string
	for _, value := range o.values() {
		ids = append(ids, value.Value)
	}
	return strings.Join(ids, ", ")
}

func findOption(options []configOption, match func(configOption) bool) (configOption, bool) {
	for _, option := range options {
		if match(option) {
			return option, true
		}
	}
	return configOption{}, false
}

// run initializes, opens the session, chooses mode, model and effort, and
// sends the prompt. It returns what the turn left, or an outcome decided
// before any prompt, or ctx's error.
func (c *conversation) run() (turnEvidence, *Outcome, error) {
	var init initializeResult
	err := c.conn.call(c.ctx, "initialize", map[string]any{
		"protocolVersion": 1,
		"clientInfo":      map[string]any{"name": "peeragent", "title": "peeragent", "version": version.Version},
		"clientCapabilities": map[string]any{
			"fs":       map[string]any{"readTextFile": false, "writeTextFile": false},
			"terminal": false,
		},
	}, &init)
	if evidence, stop := c.stopped(err); stop {
		return evidence, nil, c.ctx.Err()
	}
	if outcome := versionRefusal(init.AgentInfo.Version); outcome != nil {
		return turnEvidence{}, outcome, nil
	}

	session, err := c.openSession()
	if evidence, stop := c.stopped(err); stop {
		return evidence, nil, c.ctx.Err()
	}
	c.session = session.SessionID
	c.turn.report(executil.Progress{Event: "session", AgentSession: c.session})

	if outcome, err := c.choose(session); outcome != nil || err != nil {
		if evidence, stop := c.stopped(err); stop {
			return evidence, nil, c.ctx.Err()
		}
		return turnEvidence{}, outcome, nil
	}
	return c.prompt()
}

// stopped turns a failed request into evidence: a JSON-RPC error, or the
// agent having gone. It reports false for a nil error.
func (c *conversation) stopped(err error) (turnEvidence, bool) {
	if err == nil {
		return turnEvidence{}, false
	}
	var rerr *rpcError
	if errors.As(err, &rerr) {
		return turnEvidence{RPCError: rerr}, true
	}
	// The agent went away, or ctx ended: stderr is what is left to read.
	return turnEvidence{}, true
}

var versionPattern = regexp.MustCompile(`^(?:v|agy_acp_server_)?(\d+)\.(\d+)\.(\d+)`)

// versionRefusal refuses an agy whose ACP server is too old; a version it
// cannot read is let through.
func versionRefusal(reported string) *Outcome {
	match := versionPattern.FindStringSubmatch(strings.TrimSpace(reported))
	if match == nil {
		return nil
	}
	for i, want := range minimumVersion {
		got, _ := strconv.Atoi(match[i+1])
		if got != want {
			if got > want {
				return nil
			}
			return &Outcome{Kind: KindFailed, Message: fmt.Sprintf(
				"Antigravity CLI %s is too old for peeragent, which needs %d.%d.%d or later; update it with `agy update`",
				reported, minimumVersion[0], minimumVersion[1], minimumVersion[2])}
		}
	}
	return nil
}

func (c *conversation) sessionParams(id string) map[string]any {
	params := map[string]any{"cwd": c.opts.CWD, "mcpServers": []any{}}
	if id != "" {
		params["sessionId"] = id
	}
	return params
}

// openSession starts a conversation, or resumes the job's one: session/resume
// restores it without replaying history, and session/load is the fallback.
func (c *conversation) openSession() (sessionResult, error) {
	var session sessionResult
	if c.opts.Resume == "" {
		err := c.conn.call(c.ctx, "session/new", c.sessionParams(""), &session)
		return session, err
	}
	err := c.conn.call(c.ctx, "session/resume", c.sessionParams(c.opts.Resume), &session)
	var rerr *rpcError
	if err != nil && errors.As(err, &rerr) && rerr.Code != authRequiredCode {
		// load replays the history as updates; the turn ignores them until
		// the prompt is sent.
		session = sessionResult{}
		err = c.conn.call(c.ctx, "session/load", c.sessionParams(c.opts.Resume), &session)
	}
	if err == nil && session.SessionID == "" {
		session.SessionID = c.opts.Resume
	}
	return session, err
}

// choose sets accept-edits, the model and the effort, from what the session
// offers: model and effort ids are only listed signed in with network.
func (c *conversation) choose(session sessionResult) (*Outcome, error) {
	if offersMode(session, "accept-edits") {
		if err := c.conn.call(c.ctx, "session/set_mode", map[string]any{"sessionId": c.session, "modeId": "accept-edits"}, nil); err != nil {
			return nil, err
		}
	}
	options := session.ConfigOptions
	set := func(option configOption, value string) error {
		if option.current() == value {
			return nil
		}
		var reply struct {
			ConfigOptions []configOption `json:"configOptions"`
		}
		err := c.conn.call(c.ctx, "session/set_config_option", map[string]any{"sessionId": c.session, "configId": option.ID, "value": value}, &reply)
		if err == nil && len(reply.ConfigOptions) > 0 {
			options = reply.ConfigOptions
		}
		return err
	}
	if c.opts.Model != "" {
		option, ok := findOption(options, func(o configOption) bool { return o.ID == "model" })
		if !ok {
			return &Outcome{Kind: KindFailed, Message: fmt.Sprintf("Antigravity offered no model choice for this session, so %s cannot be selected; check that agy is signed in and online", c.opts.Model)}, nil
		}
		value := option.match(c.opts.Model)
		if value == "" {
			return &Outcome{Kind: KindFailed, Message: fmt.Sprintf("Antigravity does not offer %s here; it offers %s", c.opts.Model, option.offered())}, nil
		}
		if err := set(option, value); err != nil {
			return nil, err
		}
	}
	if c.opts.Effort != "" {
		// A model without thinking levels offers none; the effort is moot.
		option, ok := findOption(options, func(o configOption) bool { return o.Category == "thought_level" })
		if ok {
			value := option.match(c.opts.Effort)
			if value == "" {
				return &Outcome{Kind: KindFailed, Message: fmt.Sprintf("Antigravity does not offer effort %s for %s; it offers %s", c.opts.Effort, c.opts.Model, option.offered())}, nil
			}
			if err := set(option, value); err != nil {
				return nil, err
			}
		}
	}
	return nil, nil
}

func offersMode(session sessionResult, mode string) bool {
	if session.Modes != nil {
		for _, offered := range session.Modes.AvailableModes {
			if offered.ID == mode {
				return true
			}
		}
	}
	option, ok := findOption(session.ConfigOptions, func(o configOption) bool { return o.Category == "mode" })
	return ok && option.match(mode) != ""
}

// prompt sends the task as one text block and waits for the turn to end.
// Cancellation asks agy to cancel the turn and waits briefly for its answer.
func (c *conversation) prompt() (turnEvidence, *Outcome, error) {
	c.turn.begin(c.session)
	id, reply, err := c.conn.start("session/prompt", map[string]any{
		"sessionId": c.session,
		"prompt":    []any{map[string]any{"type": "text", "text": c.opts.Prompt}},
	})
	if err != nil {
		evidence, _ := c.stopped(err)
		return c.turn.evidence(evidence), nil, nil
	}
	var msg rpcMessage
	select {
	case msg = <-reply:
	case <-c.ctx.Done():
		_ = c.conn.notify("session/cancel", map[string]any{"sessionId": c.session})
		timer := time.NewTimer(cancelGrace)
		select {
		case <-reply:
		case <-c.conn.closed:
		case <-timer.C:
		}
		timer.Stop()
		c.conn.forget(id)
		return c.turn.evidence(turnEvidence{}), nil, c.ctx.Err()
	case <-c.conn.closed:
		select {
		case msg = <-reply:
		default:
			c.conn.forget(id)
			return c.turn.evidence(turnEvidence{}), nil, nil
		}
	}
	if msg.Error != nil {
		return c.turn.evidence(turnEvidence{RPCError: msg.Error}), nil, nil
	}
	var answer struct {
		StopReason string `json:"stopReason"`
	}
	_ = json.Unmarshal(msg.Result, &answer)
	return c.turn.evidence(turnEvidence{StopReason: answer.StopReason}), nil, nil
}

// answerRequest answers what the agent asks the client. A job has nobody to
// ask: permissions are allowed once, as auto-approval would; native questions
// are cancelled so the agent decides for itself.
func answerRequest(method string, params json.RawMessage) (any, *rpcError) {
	switch method {
	case "session/request_permission":
		var request struct {
			ToolCall struct {
				ToolCallID string `json:"toolCallId"`
			} `json:"toolCall"`
			Options []struct {
				OptionID string `json:"optionId"`
				Kind     string `json:"kind"`
			} `json:"options"`
		}
		_ = json.Unmarshal(params, &request)
		cancelled := map[string]any{"outcome": map[string]any{"outcome": "cancelled"}}
		// Questions share the permission method; their choices are answers.
		if strings.HasPrefix(request.ToolCall.ToolCallID, "interaction_") {
			return cancelled, nil
		}
		for _, kind := range []string{"allow_once", "allow_always"} {
			for _, option := range request.Options {
				if option.Kind == kind && option.OptionID != "" {
					return map[string]any{"outcome": map[string]any{"outcome": "selected", "optionId": option.OptionID}}, nil
				}
			}
		}
		return cancelled, nil
	case "elicitation/create":
		return map[string]any{"action": "cancel"}, nil
	default:
		return nil, &rpcError{Code: -32601, Message: "Method not found: " + method}
	}
}

// turn follows the prompt's session/update stream: agent text, split at tool
// calls, and progress for the job's status.
type turn struct {
	ctx context.Context

	mu      sync.Mutex
	active  bool
	session string
	tools   int
	// text is all agent text this turn; segment the text since the last tool
	// call; chunk the last chunk since then.
	text        strings.Builder
	segment     strings.Builder
	chunk       string
	lastSegment string
	progressErr error
}

func (t *turn) begin(session string) {
	t.mu.Lock()
	t.active, t.session = true, session
	t.mu.Unlock()
}

func (t *turn) started() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.active
}

type sessionUpdate struct {
	Update struct {
		Kind    string `json:"sessionUpdate"`
		Content struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		Title    string `json:"title"`
		ToolKind string `json:"kind"`
	} `json:"update"`
}

func (t *turn) update(params json.RawMessage) {
	var update sessionUpdate
	if json.Unmarshal(params, &update) != nil {
		return
	}
	t.mu.Lock()
	if !t.active {
		// Before the prompt: a loaded session's replayed history.
		t.mu.Unlock()
		return
	}
	var progress *executil.Progress
	switch update.Update.Kind {
	case "agent_message_chunk":
		if update.Update.Content.Type == "text" {
			text := update.Update.Content.Text
			t.text.WriteString(text)
			t.segment.WriteString(text)
			t.chunk = text
		}
	case "tool_call":
		t.tools++
		title := strings.TrimSpace(update.Update.Title)
		if title == "" {
			title = update.Update.ToolKind
		}
		progress = &executil.Progress{Event: "tool:" + executil.MessagePreview(title), AgentSession: t.session}
		if finished := t.segment.String(); strings.TrimSpace(finished) != "" {
			t.lastSegment = finished
			progress.Message = finished
		}
		progress.LastMessage = executil.MessagePreview(t.lastSegment)
		t.segment.Reset()
		t.chunk = ""
	}
	t.mu.Unlock()
	if progress != nil {
		t.report(*progress)
	}
}

// evidence completes e with what the turn streamed: its error report, kept
// apart from the agent's own text.
func (t *turn) evidence(e turnEvidence) turnEvidence {
	t.mu.Lock()
	defer t.mu.Unlock()
	all, segment := t.text.String(), t.segment.String()
	e.ToolCalls = t.tools
	e.Text = all
	if report := errorReport("", segment); report != "" {
		e.ErrorReport, e.Text = report, strings.TrimSuffix(all, segment)
		t.segment.Reset()
	} else if report := errorReport(t.chunk, ""); report != "" {
		e.ErrorReport, e.Text = report, strings.TrimSuffix(all, t.chunk)
		trimmed := strings.TrimSuffix(segment, t.chunk)
		t.segment.Reset()
		t.segment.WriteString(trimmed)
	}
	return e
}

// message is the agent text after the last tool call, or the last text
// before it when the turn ended on a tool call.
func (t *turn) message() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if segment := t.segment.String(); strings.TrimSpace(segment) != "" {
		return segment
	}
	return t.lastSegment
}

func (t *turn) report(progress executil.Progress) {
	if err := executil.ReportProgress(t.ctx, progress); err != nil {
		t.mu.Lock()
		if t.progressErr == nil {
			t.progressErr = err
		}
		t.mu.Unlock()
	}
}

func (t *turn) progressError() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.progressErr
}
