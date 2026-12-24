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
	"runtime"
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
	// Env is added to agy's environment, after the job's; EnvRemoved names
	// variables dropped from it.
	Env        []string
	EnvRemoved []string
	// Watch is given a reader of agy's usage once agy starts, and returns
	// what is called just before agy is stopped: final is false when the
	// attempt was cancelled and every moment counts.
	Watch func(read ReadUsage) (done func(final bool))
}

// Attempt is one run of `agy acp` on one account.
type Attempt struct {
	// Session is the conversation the attempt ran, once one existed.
	Session string
	Outcome Outcome
	// BeforeWork says the attempt streamed no tool call and no agent text
	// besides the error itself: the same prompt can start again elsewhere.
	BeforeWork bool
	// TurnStarted says agy took the prompt: it streamed the turn's first
	// update, or answered the prompt with a stop reason. A prompt agy refused,
	// never read, or died before answering did not start a turn.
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

// limits bound every wait on agy. All are starting values.
var limits = struct {
	// finish is how long agy gets to shut down after its stdin closes,
	// saving the conversation, before its group is stopped.
	finish time.Duration
	// cancel is how long a cancelled prompt gets to answer, and cancelExit
	// how long agy then gets to exit. Cancellation stops the worker 5 s after
	// asking it to stop; agy's group is stopped well inside that.
	cancel, cancelExit time.Duration
	// setupQuiet is how long agy may send nothing while a job's request before
	// the prompt waits. agy usually answers in seconds, but its process start
	// and the backend it starts for its first session are silent, and behind a
	// busy disk they have taken minutes. A machine under pressure
	// (stallPressurePct) grants one stallExtension more. probeQuiet is the same
	// wait for a sign-in or quota probe, which runs no job.
	setupQuiet, probeQuiet time.Duration
	// A turn has no time limit: a long command keeps agy quiet for as long as
	// it runs. After turnQuiet with no word from agy, peeragent asks whether
	// agy still answers; with no answer, and nothing else, within
	// aliveWithin, the turn has stalled. If the attempt's own scope shows
	// memory or CPU "full" pressure over the last minute at or above
	// stallPressurePct, grant one stallExtension before failing as local_stall.
	turnQuiet, aliveWithin time.Duration
	stallExtension         time.Duration
	stallPressurePct       float64
}{
	finish:           30 * time.Second,
	cancel:           2 * time.Second,
	cancelExit:       1500 * time.Millisecond,
	setupQuiet:       10 * time.Minute,
	probeQuiet:       2 * time.Minute,
	turnQuiet:        5 * time.Minute,
	aliveWithin:      time.Minute,
	stallExtension:   2 * time.Minute,
	stallPressurePct: 25.0,
}

var (
	lookPath            = exec.LookPath
	readScopePressure   = executil.ScopePressure
	readMachinePressure = executil.MachinePressure
)

// windowsOverride lets Gemini jobs run on Windows, accepting what
// windowsRefusal names.
const windowsOverride = "PEERAGENT_GEMINI_ON_WINDOWS"

// windowsRefusal refuses Gemini jobs on Windows unless windowsOverride is 1:
// there `peeragent --cancel` cannot reach a job's worker, so a cancelled
// Gemini job would keep agy running and spending its account's quota.
func windowsRefusal(goos string, getenv func(string) string) *Outcome {
	if goos != "windows" || getenv(windowsOverride) == "1" {
		return nil
	}
	return &Outcome{Kind: KindFailed, Message: "Gemini jobs do not run on Windows yet: `peeragent --cancel` cannot reach a Windows job's worker, so a cancelled job would keep agy running; set " + windowsOverride + "=1 to run them anyway"}
}

// Exec runs one attempt and returns the job's execution result.
func Exec(ctx context.Context, opts Options) (Result, error) {
	_, result, err := RunAttempt(ctx, opts)
	return result, err
}

// RunAttempt runs the job's prompt once on agy's ACP server and classifies how
// it ended. The error is non-nil only when the attempt could not run or ctx
// was cancelled.
func RunAttempt(ctx context.Context, opts Options) (Attempt, Result, error) {
	if refused := windowsRefusal(runtime.GOOS, os.Getenv); refused != nil {
		attempt := Attempt{BeforeWork: true, Outcome: *refused}
		return attempt, attempt.result("", ""), nil
	}
	path, err := lookPath("agy")
	if err != nil {
		attempt := Attempt{BeforeWork: true, Outcome: Outcome{Kind: KindFailed, Message: "Antigravity CLI not found in PATH"}}
		return attempt, Result{ExitCode: 127}, errors.New("Antigravity CLI not found in PATH")
	}
	logPath, keep := claimLogPath(executil.JobDir(ctx))
	if !keep && logPath != "" {
		defer os.Remove(logPath)
	}
	kept := logPath
	if !keep {
		kept = ""
	}
	t := &turn{ctx: ctx}
	proc, err := executil.StartInteractive(ctx, executil.InteractiveOptions{
		Name:            path,
		Args:            buildArgs(opts, logPath),
		CWD:             opts.CWD,
		KeepTerminalEnv: opts.KeepTerminalEnv,
		Env:             opts.Env,
		EnvRemoved:      opts.EnvRemoved,
	})
	if err != nil {
		attempt := Attempt{BeforeWork: true, LogPath: kept, Outcome: Outcome{Kind: KindFailed, Message: err.Error()}}
		return attempt, Result{ExitCode: 1, AgentLogPath: kept}, err
	}
	usage := newUsageAsker(opts.CWD)
	conn := connect(proc, func(params json.RawMessage) {
		if !usage.update(params) {
			t.update(params)
		}
	}, answerRequest)
	usage.conn = conn
	var unwatch func(final bool)
	if opts.Watch != nil {
		unwatch = opts.Watch(usage.read)
	}
	c := &conversation{ctx: ctx, conn: conn, opts: opts, turn: t, usage: usage, scopeUnit: proc.ScopeUnit()}
	evidence, direct, runErr := c.run()
	if unwatch != nil {
		unwatch(runErr == nil)
	}
	evidence.LogPath, evidence.Model = logPath, opts.Model

	finishCtx, grace := ctx, limits.finish
	switch {
	case runErr != nil:
		// Cancelled: agy was told; it gets a moment to exit, inside the
		// worker's own termination window, whatever ctx says now.
		finishCtx, grace = context.WithoutCancel(ctx), limits.cancelExit
	case c.stalled:
		grace = 0
	case direct == nil && evidence.StopReason == "end_turn" && evidence.Usage && evidence.ErrorReport == "":
		// A turn that finished with usage and no report is a success whatever
		// agy logs while it shuts down, so its message is the job's now.
		if outcome := classify(evidence, time.Now()); outcome.Kind == KindSuccess {
			message := t.message()
			t.report(executil.Progress{Event: "result", AgentSession: c.session, Message: message, LastMessage: executil.MessagePreview(message), FinalReceived: true})
		}
	}
	exitCode, waitErr := proc.Finish(finishCtx, grace)
	stderr := proc.Stderr()

	attempt := Attempt{Session: c.session, TurnStarted: t.started(), LogPath: kept}
	evidence.Stderr = stderr
	switch {
	case runErr != nil:
		attempt.Outcome = Outcome{Kind: KindInterrupted, Message: runErr.Error()}
	case direct != nil:
		attempt.Outcome = *direct
	default:
		attempt.Outcome = classify(evidence, time.Now())
	}
	if attempt.Outcome.Kind == KindSuccess {
		attempt.Message = t.message()
	} else {
		attempt.Message = t.lastWords()
		attempt.BeforeWork = evidence.beforeWork()
	}

	result := attempt.result(proc.Stdout(), stderr)
	proc.ApplyScopeResult(&result)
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
		ExitCode: 1,
		Stdout:   a.Message,
		// Details are shown and kept in results; the raw stream stays in the
		// job's private transcript.
		Stderr:         safeText(stderr),
		RawStdout:      stdout,
		RawStderr:      stderr,
		AgentSession:   a.Session,
		TurnStarted:    a.TurnStarted,
		AgentLogPath:   a.LogPath,
		Failure:        a.Outcome.Failure,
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

// claimLogPath names this attempt's agy log: the first agy-acp-N.log not yet
// taken in the job folder, kept with the job. A run outside a job gets a
// private temporary log, read to classify the attempt and then removed (keep
// is false). The log names the signed-in account: it is created private.
func claimLogPath(dir string) (path string, keep bool) {
	if dir == "" {
		file, err := os.CreateTemp("", "peeragent-agy-acp-*.log")
		if err != nil {
			return "", false
		}
		_ = file.Close()
		return file.Name(), false
	}
	for n := 1; n <= 1000; n++ {
		path := filepath.Join(dir, fmt.Sprintf("agy-acp-%d.log", n))
		file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			_ = file.Close()
			return path, true
		}
		if !errors.Is(err, fs.ErrExist) {
			return "", false
		}
	}
	return "", false
}

// conversation drives one attempt's requests.
type conversation struct {
	ctx       context.Context
	conn      *acpConn
	opts      Options
	turn      *turn
	usage     *usageAsker
	session   string
	scopeUnit string
	// stalled says agy stopped answering; it gets no grace to shut down.
	stalled bool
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

func (c *conversation) call(method string, params any, result any) error {
	return c.callWithin(method, params, result, limits.setupQuiet)
}

// callWithin sends a request before the prompt, giving agy's silence one
// extension while its scope or the machine is under pressure.
func (c *conversation) callWithin(method string, params any, result any, quiet time.Duration) error {
	return c.conn.callExtending(c.ctx, method, params, result, quiet, func() time.Duration {
		memPct, cpuPct, _ := readScopePressure(c.scopeUnit)
		machinePct, _ := readMachinePressure()
		if max(memPct, cpuPct, machinePct) < limits.stallPressurePct {
			return 0
		}
		return limits.stallExtension
	})
}

var initializeParams = map[string]any{
	"protocolVersion": 1,
	"clientInfo":      map[string]any{"name": "peeragent", "title": "peeragent", "version": version.Version},
	"clientCapabilities": map[string]any{
		"fs":       map[string]any{"readTextFile": false, "writeTextFile": false},
		"terminal": false,
	},
}

// run initializes, opens the session, chooses mode, model and effort, and
// sends the prompt. It returns what the turn left, or an outcome decided
// before any prompt, or ctx's error.
func (c *conversation) run() (turnEvidence, *Outcome, error) {
	var init initializeResult
	if err := c.call("initialize", initializeParams, &init); err != nil {
		return c.failed(err)
	}
	if outcome := versionRefusal(init.AgentInfo.Version); outcome != nil {
		return turnEvidence{}, outcome, nil
	}
	if c.usage != nil {
		c.usage.initialized(init.AgentInfo.Version)
	}

	session, err := c.openSession()
	if err != nil {
		return c.failed(err)
	}
	c.session = session.SessionID
	c.turn.report(executil.Progress{Event: "session", AgentSession: c.session})

	if outcome, err := c.choose(session); err != nil {
		return c.failed(err)
	} else if outcome != nil {
		return turnEvidence{}, outcome, nil
	}
	return c.prompt()
}

// failed turns a request that failed into evidence: a JSON-RPC error, agy
// gone (stderr and its log say why), agy silent, or ctx ended.
func (c *conversation) failed(err error) (turnEvidence, *Outcome, error) {
	var rerr *rpcError
	var silent *silentError
	switch {
	case c.ctx.Err() != nil:
		return turnEvidence{}, nil, c.ctx.Err()
	case errors.As(err, &rerr):
		return turnEvidence{RPCError: rerr}, nil, nil
	case errors.As(err, &silent):
		c.stalled = true
		outcome := &Outcome{Kind: KindFailed, Message: silent.Error()}
		if silent.extended {
			outcome.Failure = executil.FailureLocalStall
		}
		return turnEvidence{}, outcome, nil
	default:
		return turnEvidence{}, nil, nil
	}
}

var versionPattern = regexp.MustCompile(`^(?:v|agy_acp_server_)?(\d+)\.(\d+)\.(\d+)`)

// versionRefusal refuses an agy whose ACP server is too old; a version it
// cannot read, or a development build's 0.0.0, is let through.
func versionRefusal(reported string) *Outcome {
	match := versionPattern.FindStringSubmatch(strings.TrimSpace(reported))
	if match == nil || match[1]+match[2]+match[3] == "000" {
		return nil
	}
	for i, want := range minimumVersion {
		got, _ := strconv.Atoi(match[i+1])
		if got != want {
			if got > want {
				return nil
			}
			clean := match[1] + "." + match[2] + "." + match[3]
			return &Outcome{Kind: KindFailed, Cause: CauseVersionTooOld, Message: fmt.Sprintf(
				"Antigravity CLI %s is too old for peeragent, which needs %d.%d.%d or later; update it with `agy update`",
				clean, minimumVersion[0], minimumVersion[1], minimumVersion[2])}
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
// restores it without replaying history, and session/load is the fallback
// when resume cannot restore it. A resume that met a stop of the account or
// the service (sign-in, quota, verification, busy) reports that stop: loading
// would meet it too, and fail less clearly.
func (c *conversation) openSession() (sessionResult, error) {
	var session sessionResult
	if c.opts.Resume == "" {
		err := c.callWithin("session/new", c.sessionParams(""), &session, limits.setupQuiet)
		return session, err
	}
	err := c.callWithin("session/resume", c.sessionParams(c.opts.Resume), &session, limits.setupQuiet)
	var rerr *rpcError
	if err != nil && errors.As(err, &rerr) && resumeFallsBack(rerr) {
		// load replays the history as updates; the turn ignores them until
		// the prompt is sent.
		session = sessionResult{}
		err = c.callWithin("session/load", c.sessionParams(c.opts.Resume), &session, limits.setupQuiet)
	}
	if err == nil && session.SessionID == "" {
		session.SessionID = c.opts.Resume
	}
	return session, err
}

func resumeFallsBack(rerr *rpcError) bool {
	return classify(turnEvidence{RPCError: rerr}, time.Now()).Kind == KindFailed
}

// choose sets accept-edits, the model and the effort, from what the session
// offers: model and effort ids are only listed signed in with network.
func (c *conversation) choose(session sessionResult) (*Outcome, error) {
	if offersMode(session, "accept-edits") {
		if err := c.call("session/set_mode", map[string]any{"sessionId": c.session, "modeId": "accept-edits"}, nil); err != nil {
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
		err := c.call("session/set_config_option", map[string]any{"sessionId": c.session, "configId": option.ID, "value": value}, &reply)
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

// prompt sends the task as one text block and waits for the turn to end:
// for the prompt's answer, for agy to go, for cancellation, or for agy to
// stop answering altogether.
func (c *conversation) prompt() (turnEvidence, *Outcome, error) {
	c.turn.begin(c.session)
	id, reply, err := c.conn.start("session/prompt", map[string]any{
		"sessionId": c.session,
		"prompt":    []any{map[string]any{"type": "text", "text": c.opts.Prompt}},
	})
	if err != nil {
		// agy's input is closed: it has gone, or stopped reading.
		return c.turn.evidence(turnEvidence{}), nil, nil
	}
	quiet := time.NewTimer(limits.turnQuiet)
	defer quiet.Stop()
	var (
		aliveID    int64
		aliveReply <-chan rpcMessage
		aliveBy    <-chan time.Time
		extended   bool
	)
	heard := func() {
		quiet.Reset(limits.turnQuiet)
		extended = false
		if aliveReply != nil {
			c.conn.forget(aliveID)
			aliveReply, aliveBy = nil, nil
		}
	}
	for {
		select {
		case msg := <-reply:
			heard()
			return c.answered(msg), nil, nil
		case <-c.ctx.Done():
			return c.cancel(id, reply)
		case <-c.conn.gone:
			select {
			case msg := <-reply:
				return c.answered(msg), nil, nil
			default:
				c.conn.forget(id)
				return c.turn.evidence(turnEvidence{}), nil, nil
			}
		case <-c.conn.activity:
			heard()
		case <-aliveReply:
			heard()
		case <-quiet.C:
			// An unknown method's "Method not found" is an answer: agy's
			// reading loop runs.
			aliveID, aliveReply, err = c.conn.start("peeragent/alive", map[string]any{})
			if err != nil {
				aliveReply = nil
			}
			aliveBy = time.After(limits.aliveWithin)
		case <-aliveBy:
			memPct, cpuPct, ok := readScopePressure(c.scopeUnit)
			localPressure := ok && (memPct >= limits.stallPressurePct || cpuPct >= limits.stallPressurePct)
			if localPressure && !extended {
				extended = true
				c.conn.forget(aliveID)
				aliveID, aliveReply, err = c.conn.start("peeragent/alive", map[string]any{})
				if err != nil {
					aliveReply = nil
				}
				aliveBy = time.After(limits.stallExtension)
				continue
			}
			c.conn.forget(id)
			c.conn.forget(aliveID)
			_ = c.conn.notify("session/cancel", map[string]any{"sessionId": c.session})
			c.stalled = true
			if localPressure || extended {
				silent := limits.turnQuiet + limits.aliveWithin + limits.stallExtension
				return c.turn.evidence(turnEvidence{}), &Outcome{
					Kind:    KindFailed,
					Failure: executil.FailureLocalStall,
					Message: fmt.Sprintf("Antigravity stalled under local memory/CPU pressure (memory %.1f%%, cpu %.1f%% full avg60) for %s; it was stopped", memPct, cpuPct, silent),
				}, nil
			}
			silent := limits.turnQuiet + limits.aliveWithin
			return c.turn.evidence(turnEvidence{}), &Outcome{Kind: KindFailed, Message: fmt.Sprintf("Antigravity stopped answering: nothing for %s during the turn, and no answer when asked; it was stopped", silent)}, nil
		}
	}
}

// answered reads the prompt's answer.
func (c *conversation) answered(msg rpcMessage) turnEvidence {
	if msg.Error != nil {
		return c.turn.evidence(turnEvidence{RPCError: msg.Error})
	}
	var answer struct {
		StopReason string          `json:"stopReason"`
		Usage      json.RawMessage `json:"usage"`
	}
	_ = json.Unmarshal(msg.Result, &answer)
	c.turn.accept()
	usage := len(answer.Usage) > 0 && string(answer.Usage) != "null"
	return c.turn.evidence(turnEvidence{StopReason: answer.StopReason, Usage: usage})
}

// cancel asks agy to cancel the turn and waits briefly for its answer.
func (c *conversation) cancel(id int64, reply <-chan rpcMessage) (turnEvidence, *Outcome, error) {
	_ = c.conn.notify("session/cancel", map[string]any{"sessionId": c.session})
	timer := time.NewTimer(limits.cancel)
	defer timer.Stop()
	select {
	case <-reply:
	case <-c.conn.gone:
	case <-timer.C:
	}
	c.conn.forget(id)
	return c.turn.evidence(turnEvidence{}), nil, c.ctx.Err()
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
	// accepted says agy took the prompt (Attempt.TurnStarted).
	accepted bool
	tools    int
	// text is all agent text this turn; segment the text since the last tool
	// call; lastSegment the last non-blank segment a tool call ended.
	text        strings.Builder
	segment     strings.Builder
	lastSegment string
	// chunkStart is where in segment the last chunk with any text began.
	chunkStart  int
	progressErr error
}

func (t *turn) begin(session string) {
	t.mu.Lock()
	t.active, t.session = true, session
	t.mu.Unlock()
}

func (t *turn) accept() {
	t.mu.Lock()
	t.accepted = true
	t.mu.Unlock()
}

func (t *turn) started() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.accepted
}

// sessionUpdate is one session/update. Content is an object on a message
// chunk and an array (text, diffs, terminals) on a tool call.
type sessionUpdate struct {
	SessionID string `json:"sessionId"`
	Update    struct {
		Kind     string          `json:"sessionUpdate"`
		Content  json.RawMessage `json:"content"`
		Title    string          `json:"title"`
		ToolKind string          `json:"kind"`
	} `json:"update"`
}

func (t *turn) update(params json.RawMessage) {
	var update sessionUpdate
	if json.Unmarshal(params, &update) != nil {
		return
	}
	t.mu.Lock()
	if !t.active || update.SessionID != "" && update.SessionID != t.session {
		// Before the prompt: a loaded session's replayed history; or
		// another session on the same agy, the usage read's.
		t.mu.Unlock()
		return
	}
	var progress *executil.Progress
	switch update.Update.Kind {
	case "agent_message_chunk":
		t.accepted = true
		var content struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if json.Unmarshal(update.Update.Content, &content) == nil && content.Type == "text" {
			if strings.TrimSpace(content.Text) != "" {
				t.chunkStart = t.segment.Len()
			}
			t.text.WriteString(content.Text)
			t.segment.WriteString(content.Text)
		}
	case "agent_thought_chunk", "tool_call_update", "plan":
		t.accepted = true
	case "tool_call":
		t.accepted = true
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
		t.chunkStart = 0
	}
	t.mu.Unlock()
	if progress != nil {
		t.report(*progress)
	}
}

// evidence completes e with what the turn streamed: the report agy appended,
// kept apart from the agent's own text.
func (t *turn) evidence(e turnEvidence) turnEvidence {
	t.mu.Lock()
	defer t.mu.Unlock()
	_, report := trailingReport(t.segment.String(), t.chunkStart)
	e.ToolCalls = t.tools
	e.Text = strings.TrimSuffix(t.text.String(), report)
	e.ErrorReport = strings.TrimSpace(report)
	return e
}

// message is the agent text after the last tool call, or the last text
// before it when the turn ended on a tool call: a finished turn's reply.
func (t *turn) message() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if segment := t.segment.String(); strings.TrimSpace(segment) != "" {
		return segment
	}
	return t.lastSegment
}

// lastWords is message without the report agy appended: a stopped turn's
// last words.
func (t *turn) lastWords() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if words, _ := trailingReport(t.segment.String(), t.chunkStart); strings.TrimSpace(words) != "" {
		return words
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
