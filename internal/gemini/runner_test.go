package gemini

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/nklisch/peeragent/internal/executil"
	"github.com/nklisch/peeragent/internal/testsupport/fakeagy"
)

func TestMain(m *testing.M) {
	if strings.TrimSuffix(filepath.Base(os.Args[0]), ".exe") == "agy" {
		fakeagy.Main()
		return
	}
	os.Exit(m.Run())
}

// fakeAgy puts a copy of the test binary in place of agy, serving script,
// and returns a job folder and the fake's record.
func fakeAgy(t *testing.T, script fakeagy.Script) (string, string) {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "agy")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	content, err := os.ReadFile(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bin, content, 0o755); err != nil {
		t.Fatal(err)
	}
	saved := lookPath
	lookPath = func(string) (string, error) { return bin, nil }
	t.Cleanup(func() { lookPath = saved })
	t.Setenv(windowsOverride, "1")
	return dir, fakeagy.Use(t, dir, script)
}

// shorten sets limits for one test.
func shorten(t *testing.T, set func()) {
	saved := limits
	set()
	t.Cleanup(func() { limits = saved })
}

func attemptIn(t *testing.T, ctx context.Context, dir string, opts Options) (Attempt, Result, error, time.Duration) {
	t.Helper()
	if opts.CWD == "" {
		opts.CWD = dir
	}
	if opts.Prompt == "" {
		opts.Prompt = "work"
	}
	started := time.Now()
	attempt, result, err := RunAttempt(executil.WithJobContext(ctx, "job", dir), opts)
	return attempt, result, err, time.Since(started)
}

func methodsSent(t *testing.T, record string) []string {
	var out []string
	for _, entry := range fakeagy.Read(t, record) {
		if entry.Method != "" {
			out = append(out, entry.Method)
		}
	}
	return out
}

func started(t *testing.T, record string) (agy int, children []int) {
	for _, entry := range fakeagy.Read(t, record) {
		if entry.PID != 0 && agy == 0 {
			agy = entry.PID
		}
		if entry.ChildPID != 0 {
			children = append(children, entry.ChildPID)
		}
	}
	return agy, children
}

func assertGone(t *testing.T, pids ...int) {
	t.Helper()
	for _, pid := range pids {
		deadline := time.Now().Add(2 * time.Second)
		for !processGone(pid) {
			if time.Now().After(deadline) {
				t.Fatalf("process %d outlived the attempt", pid)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
}

// Only agy taking the prompt starts a turn: a refused, unread or crashed
// prompt leaves the replies it carried unread.
func TestTurnStartsOnlyWhenAgyTakesThePrompt(t *testing.T) {
	for _, tc := range []struct {
		name    string
		script  fakeagy.Script
		started bool
	}{
		{"answered", fakeagy.Script{Reply: "ok"}, true},
		{"only thinking, then refused", fakeagy.Script{Updates: []map[string]any{{"sessionUpdate": "agent_thought_chunk", "content": map[string]any{"type": "text", "text": "hm"}}}, PromptError: &fakeagy.RPCError{Code: -32603, Message: "Internal error"}}, true},
		{"refused", fakeagy.Script{PromptError: &fakeagy.RPCError{Code: -32602, Message: "Invalid params"}}, false},
		{"crashed", fakeagy.Script{CrashInTurn: true}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, _ := fakeAgy(t, tc.script)
			attempt, _, err, _ := attemptIn(t, context.Background(), dir, Options{Resume: "earlier"})
			if err != nil || attempt.TurnStarted != tc.started {
				t.Fatalf("turn started %v (%+v), want %v; %v", attempt.TurnStarted, attempt.Outcome, tc.started, err)
			}
		})
	}
}

// A resume that met a stop of the account or the service reports that stop;
// only a session resume cannot restore falls back to load.
func TestResumeKeepsAProviderStop(t *testing.T) {
	notFound := &fakeagy.RPCError{Code: -32002, Message: "Session not found"}
	for _, tc := range []struct {
		name   string
		resume *fakeagy.RPCError
		kind   Kind
		load   bool
	}{
		{"busy", &fakeagy.RPCError{Code: -32603, Message: "UNAVAILABLE (code 503): The model is overloaded. Please try again later."}, KindBusy, false},
		{"cannot restore", &fakeagy.RPCError{Code: -32603, Message: "Failed to read session earlier"}, KindFailed, true},
		{"signed out", &fakeagy.RPCError{Code: -32000, Message: "Authentication required"}, KindSignIn, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, record := fakeAgy(t, fakeagy.Script{ResumeError: tc.resume, LoadError: notFound})
			attempt, _, err, _ := attemptIn(t, context.Background(), dir, Options{Resume: "earlier"})
			sent := methodsSent(t, record)
			loaded := strings.Contains(strings.Join(sent, " "), "session/load")
			if err != nil || attempt.Outcome.Kind != tc.kind || loaded != tc.load {
				t.Fatalf("outcome %+v, sent %v; %v", attempt.Outcome, sent, err)
			}
		})
	}
}

func TestASilentAgyIsStoppedBeforeThePrompt(t *testing.T) {
	shorten(t, func() { limits.setupQuiet = 300 * time.Millisecond })
	machinePressure(t, 0)
	dir, record := fakeAgy(t, fakeagy.Script{DeafAfter: "initialize"})
	attempt, _, err, took := attemptIn(t, context.Background(), dir, Options{})
	if err != nil || attempt.Outcome.Kind != KindFailed || !strings.Contains(attempt.Outcome.Message, "session/new") || !attempt.BeforeWork || took > 3*time.Second {
		t.Fatalf("outcome %+v before work %v in %s; %v", attempt.Outcome, attempt.BeforeWork, took, err)
	}
	pid, _ := started(t, record)
	assertGone(t, pid)
}

func machinePressure(t *testing.T, some float64) {
	t.Helper()
	scope, machine := readScopePressure, readMachinePressure
	readScopePressure = func(string) (float64, float64, bool) { return 0, 0, true }
	readMachinePressure = func() (float64, bool) { return some, true }
	t.Cleanup(func() { readScopePressure, readMachinePressure = scope, machine })
}

// Opening a session starts agy's whole backend: it gets more time on a machine under pressure, but a dead agy is
// stopped all the same.
func TestASlowResumeGetsItsTime(t *testing.T) {
	for _, tc := range []struct {
		name     string
		delay    int
		pressure float64
		kind     Kind
		failure  string
	}{
		{"past its own limit under pressure", 3500, 80, KindSuccess, ""},
		{"past its own limit on an idle machine", 60000, 0, KindFailed, ""},
		{"dead under pressure", 60000, 80, KindFailed, executil.FailureLocalStall},
	} {
		t.Run(tc.name, func(t *testing.T) {
			machinePressure(t, tc.pressure)
			dir, _ := fakeAgy(t, fakeagy.Script{ResumeDelayMS: tc.delay, Reply: "ok"})
			shorten(t, func() {
				limits.setupQuiet, limits.stallExtension = 2500*time.Millisecond, 5*time.Second
			})
			attempt, res, err, _ := attemptIn(t, context.Background(), dir, Options{Resume: "earlier"})
			if err != nil || attempt.Outcome.Kind != tc.kind || res.Failure != tc.failure || res.BeforeWork != (tc.kind == KindFailed) {
				t.Fatalf("outcome %+v, result %+v; %v", attempt.Outcome, res, err)
			}
			if tc.kind == KindFailed && !strings.Contains(attempt.Outcome.Message, "session/resume") {
				t.Fatalf("message %q", attempt.Outcome.Message)
			}
		})
	}
}

func TestAStalledTurnIsStopped(t *testing.T) {
	shorten(t, func() { limits.turnQuiet, limits.aliveWithin = 200*time.Millisecond, 300*time.Millisecond })
	origPressure := readScopePressure
	readScopePressure = func(string) (float64, float64, bool) { return 0, 0, true }
	t.Cleanup(func() { readScopePressure = origPressure })
	dir, record := fakeAgy(t, fakeagy.Script{HoldPrompt: true, DeafAfter: "session/prompt", Updates: []map[string]any{fakeagy.Text("Working.")}})
	attempt, res, err, took := attemptIn(t, context.Background(), dir, Options{})
	if err != nil || attempt.Outcome.Kind != KindFailed || attempt.Outcome.Failure != "" || res.Failure != "" || !strings.Contains(attempt.Outcome.Message, "stopped answering") || attempt.BeforeWork || took > 3*time.Second {
		t.Fatalf("outcome %+v res.Failure=%q before work %v in %s; %v", attempt.Outcome, res.Failure, attempt.BeforeWork, took, err)
	}
	pid, _ := started(t, record)
	assertGone(t, pid)
}

func TestStallUnderLocalPressureExtendsOnceThenFailsLocalStall(t *testing.T) {
	for _, tc := range []struct {
		name     string
		mem, cpu float64
		ok       bool
		wantFail string
		wantPing int
	}{
		{name: "high memory pressure extends once then local_stall", mem: 50, cpu: 0, ok: true, wantFail: executil.FailureLocalStall, wantPing: 2},
		{name: "high cpu pressure extends once then local_stall", mem: 0, cpu: 30, ok: true, wantFail: executil.FailureLocalStall, wantPing: 2},
		{name: "zero pressure fails immediately as provider failure", mem: 0, cpu: 0, ok: true, wantFail: "", wantPing: 1},
		{name: "no scope pressure fails immediately as provider failure", mem: 0, cpu: 0, ok: false, wantFail: "", wantPing: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			shorten(t, func() {
				limits.turnQuiet = 120 * time.Millisecond
				limits.aliveWithin = 150 * time.Millisecond
				limits.stallExtension = 250 * time.Millisecond
			})
			origPressure := readScopePressure
			readScopePressure = func(string) (float64, float64, bool) { return tc.mem, tc.cpu, tc.ok }
			t.Cleanup(func() { readScopePressure = origPressure })

			dir, record := fakeAgy(t, fakeagy.Script{HoldPrompt: true, DeafAfter: "session/prompt", Updates: []map[string]any{fakeagy.Text("Working.")}})
			attempt, res, err, took := attemptIn(t, context.Background(), dir, Options{})
			if err != nil || attempt.Outcome.Kind != KindFailed {
				t.Fatalf("outcome=%+v err=%v", attempt.Outcome, err)
			}
			if res.Failure != tc.wantFail || attempt.Outcome.Failure != tc.wantFail {
				t.Fatalf("failure = %q / %q, want %q (msg=%q)", res.Failure, attempt.Outcome.Failure, tc.wantFail, attempt.Outcome.Message)
			}
			pings := 0
			for _, m := range methodsSent(t, record) {
				if m == "peeragent/alive" {
					pings++
				}
			}
			if pings != tc.wantPing {
				t.Fatalf("peeragent/alive pings = %d, want %d (methods=%v)", pings, tc.wantPing, methodsSent(t, record))
			}
			if tc.wantFail == executil.FailureLocalStall && took < limits.turnQuiet+limits.aliveWithin+limits.stallExtension {
				t.Fatalf("local_stall did not wait for extension: took %s", took)
			}
			pid, _ := started(t, record)
			assertGone(t, pid)
		})
	}
}

// A turn that keeps agy quiet, as a long command does, runs on while agy
// still answers.
func TestAQuietTurnRunsOnWhileAgyAnswers(t *testing.T) {
	shorten(t, func() { limits.turnQuiet, limits.aliveWithin = 150*time.Millisecond, 300*time.Millisecond })
	dir, record := fakeAgy(t, fakeagy.Script{PromptDelayMS: 1200, Reply: "done"})
	attempt, _, err, _ := attemptIn(t, context.Background(), dir, Options{})
	if err != nil || attempt.Outcome.Kind != KindSuccess || attempt.Message != "done" {
		t.Fatalf("outcome %+v message %q; %v", attempt.Outcome, attempt.Message, err)
	}
	if sent := strings.Join(methodsSent(t, record), " "); !strings.Contains(sent, "peeragent/alive") {
		t.Fatalf("agy was never asked whether it answers: %s", sent)
	}
}

// Cancellation ends an agy that stopped reading with a large prompt still in
// its pipe, inside the worker's own termination window.
func TestCancelReachesAnAgyThatStoppedReading(t *testing.T) {
	dir, record := fakeAgy(t, fakeagy.Script{StopReadingAfter: "session/set_mode"})
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(300*time.Millisecond, cancel)
	attempt, _, err, took := attemptIn(t, ctx, dir, Options{Prompt: strings.Repeat("a large prompt ", 1<<18)})
	if err == nil || attempt.Outcome.Kind != KindInterrupted || took > 5*time.Second {
		t.Fatalf("outcome %+v in %s; %v", attempt.Outcome, took, err)
	}
	pid, _ := started(t, record)
	assertGone(t, pid)
}

// Whatever agy started ends with it, whether or not it held agy's output.
func TestWhatAgyStartedEndsWithIt(t *testing.T) {
	for _, tc := range []struct {
		name   string
		script fakeagy.Script
		kind   Kind
	}{
		{"after a turn", fakeagy.Script{Child: true, Reply: "done"}, KindSuccess},
		{"holding its output, after a turn", fakeagy.Script{Child: true, ChildHoldsOutput: true, Reply: "done"}, KindSuccess},
		{"holding its output when agy dies mid-turn", fakeagy.Script{Child: true, ChildHoldsOutput: true, CrashInTurn: true}, KindFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, record := fakeAgy(t, tc.script)
			attempt, _, err, took := attemptIn(t, context.Background(), dir, Options{})
			if err != nil || attempt.Outcome.Kind != tc.kind || took > 10*time.Second {
				t.Fatalf("outcome %+v in %s; %v", attempt.Outcome, took, err)
			}
			pid, children := started(t, record)
			if len(children) != 1 {
				t.Fatalf("children %v", children)
			}
			assertGone(t, append(children, pid)...)
		})
	}
}

// A request agy sends before anything else is answered: the connection is
// whole before its first line is read.
func TestARequestBeforeAnythingIsAnswered(t *testing.T) {
	dir, record := fakeAgy(t, fakeagy.Script{EarlyRequest: true, Reply: "ok"})
	if attempt, _, err, _ := attemptIn(t, context.Background(), dir, Options{}); err != nil || attempt.Outcome.Kind != KindSuccess {
		t.Fatalf("outcome %+v; %v", attempt.Outcome, err)
	}
	for _, entry := range fakeagy.Read(t, record) {
		if len(entry.Answer) > 0 {
			var answer struct {
				Outcome struct{ Outcome, OptionID string } `json:"outcome"`
			}
			if json.Unmarshal(entry.Answer, &answer) != nil || answer.Outcome.OptionID != "allow" {
				t.Fatalf("answer %s", entry.Answer)
			}
			return
		}
	}
	t.Fatal("the request was never answered")
}

// A run outside a job reads agy's log as a job does, then removes it.
func TestARunOutsideAJobClassifiesFromAPrivateLog(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	t.Setenv("TMP", tmp)
	dir, _ := fakeAgy(t, fakeagy.Script{Stop: "The model is overloaded. Please try again later.", StopLog: "UNAVAILABLE (code 503): The model is overloaded. retryDelay:42s]"})
	attempt, _, err := RunAttempt(context.Background(), Options{CWD: dir, Prompt: "work"})
	if err != nil || attempt.Outcome.Kind != KindBusy || attempt.Outcome.RetryDelay != 42*time.Second || attempt.LogPath != "" {
		t.Fatalf("attempt %+v; %v", attempt, err)
	}
	if left, _ := os.ReadDir(tmp); len(left) != 0 {
		t.Fatalf("left behind %v", left)
	}
}

func TestGeminiOnWindowsNeedsTheOverride(t *testing.T) {
	env := map[string]string{}
	getenv := func(name string) string { return env[name] }
	if windowsRefusal("linux", getenv) != nil || windowsRefusal("windows", getenv) == nil {
		t.Fatal("refusal outside Windows, or none on it")
	}
	env[windowsOverride] = "1"
	if windowsRefusal("windows", getenv) != nil {
		t.Fatal("the override did not let the job run")
	}
}

func TestAnswersToAgysRequests(t *testing.T) {
	question, _ := json.Marshal(map[string]any{"toolCall": map[string]any{"toolCallId": "interaction_1"}, "options": []map[string]any{{"optionId": "yes", "kind": "allow_once"}}})
	if answer, rerr := answerRequest("session/request_permission", question); rerr != nil || !strings.Contains(mustJSON(answer), `"cancelled"`) {
		t.Fatalf("a question was answered %s %v", mustJSON(answer), rerr)
	}
	if answer, _ := answerRequest("elicitation/create", nil); mustJSON(answer) != `{"action":"cancel"}` {
		t.Fatalf("elicitation %s", mustJSON(answer))
	}
	if _, rerr := answerRequest("fs/read_text_file", nil); rerr == nil || rerr.Code != -32601 {
		t.Fatalf("unknown method: %v", rerr)
	}
}

func mustJSON(v any) string {
	data, _ := json.Marshal(v)
	return string(data)
}

func TestVersionFloorAndArgs(t *testing.T) {
	for version, refused := range map[string]bool{"1.5.14": true, "1.4.99": true, "1.5.15": false, "2.0.0": false, "0.0.0-dev": false, "unknown": false} {
		if got := versionRefusal(version) != nil; got != refused {
			t.Fatalf("%s refused %v", version, got)
		}
	}
	args := strings.Join(buildArgs(Options{CWD: "/w", FullAccess: true, GeminiDir: "/a", AppDataDir: "antigravity-acp"}, "/j/agy-acp-1.log"), " ")
	if args != "acp --gemini-dir /a --app-data-dir antigravity-acp --log-file /j/agy-acp-1.log --dangerously-skip-permissions --add-dir /w" {
		t.Fatalf("args %s", args)
	}
}
