package codex

import (
	"context"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/nklisch/peeragent/internal/executil"
	"github.com/nklisch/peeragent/internal/testsupport"
)

func TestExecWithRunnerSendsPromptOnStdin(t *testing.T) {
	stubLookPath(t)
	prompt := strings.Repeat("quotes: \" & | % !\r\nUnicode: café 日本語\n", 2000)
	for _, resume := range []string{"", "fixture-thread"} {
		for _, fullAccess := range []bool{false, true} {
			run := &testsupport.RecordingRunner{}
			_, err := ExecWithRunner(context.Background(), run, Options{
				CWD: "/repo", Prompt: prompt, Resume: resume, FullAccess: fullAccess,
			})
			if err != nil {
				t.Fatal(err)
			}
			if run.Stdin != prompt {
				t.Fatal("prompt changed on stdin")
			}
			if run.Args[len(run.Args)-1] != "-" {
				t.Fatalf("missing stdin marker: %q", run.Args)
			}
			for _, arg := range run.Args {
				if strings.Contains(arg, "quotes:") {
					t.Fatal("prompt leaked into argv")
				}
			}
		}
	}
}

func TestExecWithRunnerBuildsArgv(t *testing.T) {
	stubLookPath(t)
	run := &testsupport.RecordingRunner{Result: Result{ExitCode: 0, Stdout: "ok"}}

	result, err := ExecWithRunner(context.Background(), run, Options{CWD: "/repo", Prompt: "do work"})
	if err != nil {
		t.Fatal(err)
	}
	if result.Stdout != "ok" {
		t.Fatalf("Stdout = %q", result.Stdout)
	}
	if run.CWD != "/repo" {
		t.Fatalf("cwd = %q", run.CWD)
	}
	wantArgs := []string{
		"exec",
		"--json",
		"--cd", "/repo",
		"--sandbox", "workspace-write",
		"--skip-git-repo-check",
		"-c", `approval_policy="on-request"`,
		"-c", `approvals_reviewer="auto_review"`,
		"-c", `model_reasoning_effort="high"`,
		"-c", "agents.max_threads=12",
		"-",
	}
	if !reflect.DeepEqual(run.Args, wantArgs) {
		t.Fatalf("args = %#v, want %#v", run.Args, wantArgs)
	}
	if run.Name == "" {
		t.Fatal("expected codex path")
	}
}

func TestExecWithRunnerBuildsFullAccessArgv(t *testing.T) {
	stubLookPath(t)
	run := &testsupport.RecordingRunner{Result: Result{ExitCode: 0}}

	_, err := ExecWithRunner(context.Background(), run, Options{CWD: "/repo", Prompt: "do work", FullAccess: true})
	if err != nil {
		t.Fatal(err)
	}

	wantArgs := []string{
		"exec",
		"--json",
		"--cd", "/repo",
		"--dangerously-bypass-approvals-and-sandbox",
		"--skip-git-repo-check",
		"-c", `model_reasoning_effort="high"`,
		"-c", "agents.max_threads=12",
		"-",
	}
	if !reflect.DeepEqual(run.Args, wantArgs) {
		t.Fatalf("args = %#v, want %#v", run.Args, wantArgs)
	}
}

func TestExecWithRunnerBuildsProfileArgv(t *testing.T) {
	stubLookPath(t)
	run := &testsupport.RecordingRunner{Result: Result{ExitCode: 0}}

	_, err := ExecWithRunner(context.Background(), run, Options{CWD: "/repo", Prompt: "do work", Profile: "peeragent"})
	if err != nil {
		t.Fatal(err)
	}

	wantArgs := []string{
		"exec",
		"--json",
		"--cd", "/repo",
		"--sandbox", "workspace-write",
		"--skip-git-repo-check",
		"--profile", "peeragent",
		"-c", `approval_policy="on-request"`,
		"-c", `approvals_reviewer="auto_review"`,
		"-c", `model_reasoning_effort="high"`,
		"-c", "agents.max_threads=12",
		"-",
	}
	if !reflect.DeepEqual(run.Args, wantArgs) {
		t.Fatalf("args = %#v, want %#v", run.Args, wantArgs)
	}
}

func TestExecWithRunnerBuildsModelArgv(t *testing.T) {
	stubLookPath(t)
	run := &testsupport.RecordingRunner{Result: Result{ExitCode: 0}}

	_, err := ExecWithRunner(context.Background(), run, Options{CWD: "/repo", Prompt: "do work", Model: "gpt-5.6-luna"})
	if err != nil {
		t.Fatal(err)
	}

	wantArgs := []string{
		"exec",
		"--json",
		"--cd", "/repo",
		"--sandbox", "workspace-write",
		"--skip-git-repo-check",
		"-c", `approval_policy="on-request"`,
		"-c", `approvals_reviewer="auto_review"`,
		"--model", "gpt-5.6-luna",
		"-c", `model_reasoning_effort="high"`,
		"-c", "agents.max_threads=12",
		"-",
	}
	if !reflect.DeepEqual(run.Args, wantArgs) {
		t.Fatalf("args = %#v, want %#v", run.Args, wantArgs)
	}
}

func TestExecWithRunnerBuildsGPT6ModelArgv(t *testing.T) {
	stubLookPath(t)
	for _, model := range []string{"gpt-6-astra", "gpt-6-luna", "gpt-6-sol", "gpt-6.1-sol", "gpt-6.2-sol", "gpt-6.2-astra", "gpt-6.3-astra"} {
		t.Run(model, func(t *testing.T) {
			run := &testsupport.RecordingRunner{Result: Result{ExitCode: 0}}

			_, err := ExecWithRunner(context.Background(), run, Options{CWD: "/repo", Prompt: "do work", Model: model})
			if err != nil {
				t.Fatal(err)
			}

			wantArgs := []string{
				"exec",
				"--json",
				"--cd", "/repo",
				"--sandbox", "workspace-write",
				"--skip-git-repo-check",
				"-c", `approval_policy="on-request"`,
				"-c", `approvals_reviewer="auto_review"`,
				"--model", model,
				"-c", `model_reasoning_effort="high"`,
				"-c", "agents.max_threads=12",
				"-",
			}
			if !reflect.DeepEqual(run.Args, wantArgs) {
				t.Fatalf("args = %#v, want %#v", run.Args, wantArgs)
			}
		})
	}
}

func TestExecWithRunnerBuildsLowEffortArgv(t *testing.T) {
	stubLookPath(t)
	run := &testsupport.RecordingRunner{Result: Result{ExitCode: 0}}

	_, err := ExecWithRunner(context.Background(), run, Options{CWD: "/repo", Prompt: "do work", Effort: "low"})
	if err != nil {
		t.Fatal(err)
	}

	wantArgs := []string{
		"exec",
		"--json",
		"--cd", "/repo",
		"--sandbox", "workspace-write",
		"--skip-git-repo-check",
		"-c", `approval_policy="on-request"`,
		"-c", `approvals_reviewer="auto_review"`,
		"-c", `model_reasoning_effort="low"`,
		"-c", "agents.max_threads=12",
		"-",
	}
	if !reflect.DeepEqual(run.Args, wantArgs) {
		t.Fatalf("args = %#v, want %#v", run.Args, wantArgs)
	}
}

func TestExecWithRunnerBuildsHighEffortArgv(t *testing.T) {
	stubLookPath(t)
	run := &testsupport.RecordingRunner{Result: Result{ExitCode: 0}}

	_, err := ExecWithRunner(context.Background(), run, Options{CWD: "/repo", Prompt: "do work", Effort: "high"})
	if err != nil {
		t.Fatal(err)
	}

	wantArgs := []string{
		"exec",
		"--json",
		"--cd", "/repo",
		"--sandbox", "workspace-write",
		"--skip-git-repo-check",
		"-c", `approval_policy="on-request"`,
		"-c", `approvals_reviewer="auto_review"`,
		"-c", `model_reasoning_effort="high"`,
		"-c", "agents.max_threads=12",
		"-",
	}
	if !reflect.DeepEqual(run.Args, wantArgs) {
		t.Fatalf("args = %#v, want %#v", run.Args, wantArgs)
	}
}

func TestExecWithRunnerBuildsXHighEffortArgv(t *testing.T) {
	stubLookPath(t)
	run := &testsupport.RecordingRunner{Result: Result{ExitCode: 0}}

	_, err := ExecWithRunner(context.Background(), run, Options{CWD: "/repo", Prompt: "do work", Effort: "xhigh"})
	if err != nil {
		t.Fatal(err)
	}

	wantArgs := []string{
		"exec",
		"--json",
		"--cd", "/repo",
		"--sandbox", "workspace-write",
		"--skip-git-repo-check",
		"-c", `approval_policy="on-request"`,
		"-c", `approvals_reviewer="auto_review"`,
		"-c", `model_reasoning_effort="xhigh"`,
		"-c", "agents.max_threads=12",
		"-",
	}
	if !reflect.DeepEqual(run.Args, wantArgs) {
		t.Fatalf("args = %#v, want %#v", run.Args, wantArgs)
	}
}

func TestExecWithRunnerBuildsResumeArgv(t *testing.T) {
	stubLookPath(t)
	run := &testsupport.RecordingRunner{Result: Result{ExitCode: 0}}

	_, err := ExecWithRunner(context.Background(), run, Options{CWD: "/repo", Prompt: "continue work", Model: "gpt-5.6-sol", Resume: "019e6be9-b530-7ef3-96aa-989712db6ebb"})
	if err != nil {
		t.Fatal(err)
	}

	wantArgs := []string{
		"exec",
		"resume",
		"--json",
		"--skip-git-repo-check",
		"-c", `approval_policy="on-request"`,
		"-c", `approvals_reviewer="auto_review"`,
		"--model", "gpt-5.6-sol",
		"-c", `model_reasoning_effort="high"`,
		"-c", "agents.max_threads=12",
		"019e6be9-b530-7ef3-96aa-989712db6ebb",
		"-",
	}
	if !reflect.DeepEqual(run.Args, wantArgs) {
		t.Fatalf("args = %#v, want %#v", run.Args, wantArgs)
	}
}

func TestExecWithRunnerNormalizesJSONL(t *testing.T) {
	stubLookPath(t)
	run := &testsupport.RecordingRunner{Result: Result{ExitCode: 0, Stdout: `{"type":"thread.started","thread_id":"thread-1"}
	{"type":"item.completed","item":{"type":"agent_message","text":"I am checking the repo."}}
	{"type":"item.completed","item":{"type":"tool_call","text":"ignored"}}
	{"type":"item.completed","item":{"type":"agent_message","text":"done"}}
	`}}

	result, err := ExecWithRunner(context.Background(), run, Options{CWD: "/repo", Prompt: "do work"})
	if err != nil {
		t.Fatal(err)
	}
	if result.AgentSession != "thread-1" {
		t.Fatalf("AgentSession = %q", result.AgentSession)
	}
	if result.Stdout != "done" {
		t.Fatalf("Stdout = %q", result.Stdout)
	}
}

func stubLookPath(t *testing.T) {
	t.Helper()
	previous := lookPath
	lookPath = func(name string) (string, error) {
		return "/test/bin/" + name, nil
	}
	t.Cleanup(func() {
		lookPath = previous
	})
}

func TestCapacityClassificationAndOrphanFiltering(t *testing.T) {
	raw := "Orphan custom tool call: call_123\nimportant diagnostic\n"
	res := Result{ExitCode: 1, Stdout: "{\"type\":\"thread.started\",\"thread_id\":\"session-capacity\"}\n{\"type\":\"turn.failed\",\"error\":{\"message\":\"Selected model is at capacity\"}}", Stderr: raw}
	normalizeJSONResult(&res)
	if !res.CapacityExhausted || res.AgentSession != "session-capacity" || res.Stderr != "important diagnostic" || res.RawStderr != raw {
		t.Fatalf("capacity normalization: %#v", res)
	}
	res = Result{Stdout: `{"type":"item.completed","item":{"type":"agent_message","text":"Added detection for Selected model is at capacity"}}`}
	normalizeJSONResult(&res)
	if res.CapacityExhausted {
		t.Fatal("ordinary final message classified as capacity failure")
	}
}

func TestRecoveredCapacityDiagnosticDoesNotRetryCompletedWork(t *testing.T) {
	res := Result{Stdout: `{"type":"error","message":"Selected model is at capacity"}
{"type":"item.completed","item":{"type":"agent_message","text":"done"}}
{"type":"turn.completed"}`, Stderr: "Selected model is at capacity"}
	normalizeJSONResult(&res)
	if res.CapacityExhausted || res.Stdout != "done" {
		t.Fatalf("completed turn: %#v", res)
	}
}

func TestCapacityClassificationUsesTerminalOutcome(t *testing.T) {
	for _, tt := range []struct {
		name, stdout, stderr string
		wantCapacity         bool
	}{
		{"ordinary failure after capacity history", `{"type":"thread.started","thread_id":"review-session"}
{"type":"error","message":"Selected model is at capacity, retrying"}
{"type":"turn.failed","error":{"message":"Authentication token expired"}}`, "", false},
		{"ordinary failure with historical stderr", `{"type":"turn.failed","error":{"message":"Authentication token expired"}}`, "WARN recovered earlier error: Selected model is at capacity", false},
		{"ordinary failure with capacity diagnostic on stderr", `{"type":"turn.failed","error":{"message":"Authentication token expired"}}`, "Selected model is at capacity", false},
		{"stderr historical mention without terminal event", "", "WARN recovered earlier error: Selected model is at capacity", false},
		{"stderr diagnostic without terminal event", "", "Selected model is at capacity", true},
		{"stderr error diagnostic without terminal event", "", "error: Selected model is at capacity, try again later", true},
		{"ordinary quoted diagnostic", `{"type":"turn.failed","error":{"message":"Failed to write 'Selected model is at capacity.log'"}}`, "", false},
		{"later capacity terminal event", `{"type":"turn.failed","error":{"message":"Authentication token expired"}}
{"type":"turn.failed","error":{"message":"Selected model is at capacity"}}`, "", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			res := Result{ExitCode: 1, Stdout: tt.stdout, Stderr: tt.stderr}
			normalizeJSONResult(&res)
			if res.CapacityExhausted != tt.wantCapacity {
				t.Fatalf("capacity = %v, want %v: %#v", res.CapacityExhausted, tt.wantCapacity, res)
			}
		})
	}
}

func TestOrphanFilteringPreservesQuotedFilename(t *testing.T) {
	raw := "Orphan custom tool call: call_123\nERROR failed to write diagnostic file '/repo/Orphan custom tool call.log': Permission denied\n"
	res := Result{Stderr: raw}
	normalizeJSONResult(&res)
	want := "ERROR failed to write diagnostic file '/repo/Orphan custom tool call.log': Permission denied"
	if res.Stderr != want || res.RawStderr != raw {
		t.Fatalf("stderr normalization: %#v", res)
	}
}

func TestResumeKeepsProfileOnParentCommand(t *testing.T) {
	args := buildArgs(Options{Profile: "retry-profile", Resume: "session", Prompt: "continue"}, "")
	wantPrefix := []string{"exec", "--profile", "retry-profile", "resume", "--json"}
	if !reflect.DeepEqual(args[:len(wantPrefix)], wantPrefix) {
		t.Fatalf("resume profile: %q", args)
	}
}

func TestNestedWorkspaceJobDirectoryGrant(t *testing.T) {
	stubLookPath(t)
	top := t.TempDir()
	jobDir := filepath.Join(top, ".peeragent", "jobs", "job")
	nested := filepath.Join(top, "nested")
	for _, tc := range []struct {
		name, cwd, dir, resume string
		fullAccess, wantGrant  bool
	}{
		{name: "nested launch", cwd: nested, dir: jobDir, wantGrant: true},
		{name: "nested resume", cwd: nested, dir: jobDir, resume: "session", wantGrant: true},
		{name: "checkout launch", cwd: top, dir: jobDir},
		{name: "full access", cwd: nested, dir: jobDir, fullAccess: true},
		{name: "Git admin", cwd: nested, dir: filepath.Join(top, ".git", "peeragent", "jobs", "job")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := &testsupport.RecordingRunner{}
			ctx := executil.WithJobContext(context.Background(), "job", tc.dir)
			_, err := ExecWithRunner(ctx, run, Options{CWD: tc.cwd, Resume: tc.resume, FullAccess: tc.fullAccess})
			if err != nil {
				t.Fatal(err)
			}
			i := slices.Index(run.Args, "--add-dir")
			if (i >= 0) != tc.wantGrant {
				t.Fatalf("unexpected writable directory arguments: %q", run.Args)
			}
			if tc.wantGrant && (run.Args[i+1] != jobDir || (tc.resume != "" && i > slices.Index(run.Args, "resume"))) {
				t.Fatalf("job directory grant must target the job on the parent command: %q", run.Args)
			}
		})
	}
}

func TestTerminalStreamEnvelopes(t *testing.T) {
	for _, stream := range []string{
		`{"type":"task_complete","last_agent_message":"final from terminal"}`,
		`{"type":"event_msg","payload":{"type":"task_complete","last_agent_message":"final from terminal"}}`,
		`{"type":"response_item","payload":{"type":"message","role":"assistant","phase":"final_answer","content":[{"type":"output_text","text":"final from terminal"}]}}`,
		`{"type":"item.completed","item":{"type":"agent_message","phase":"final_answer","text":"final from terminal"}}`,
	} {
		state := streamState{}
		progress, changed := state.consume(stream)
		if !changed || !progress.FinalReceived || progress.Message != "final from terminal" || !state.success {
			t.Fatalf("terminal stream %s: %#v", stream, state)
		}
		res := Result{Stdout: stream, ExitCode: -1, CompletionStopped: true}
		normalizeJSONResult(&res)
		if res.ExitCode != 0 || res.Stdout != "final from terminal" {
			t.Fatalf("completion outcome: %#v", res)
		}
	}
}

func TestProgressMessageDoesNotEndTurn(t *testing.T) {
	state := streamState{}
	progress, _ := state.consume(`{"type":"item.completed","item":{"type":"agent_message","text":"Still working"}}`)
	if progress.FinalReceived || state.terminal {
		t.Fatal("progress started shutdown")
	}
	state.consume(`{"type":"turn.failed","error":{"message":"Selected model is at capacity"}}`)
	res := Result{Stdout: `{"type":"turn.failed","error":{"message":"Selected model is at capacity"}}`, CompletionStopped: true}
	normalizeJSONResult(&res)
	if !res.CapacityExhausted || res.ExitCode != 1 {
		t.Fatalf("capacity shutdown outcome: %#v", res)
	}
}

func TestTurnCompletionRevokedByActivity(t *testing.T) {
	for _, activity := range []string{
		`{"type":"turn.started"}`, `{"type":"item.started","item":{"type":"command_execution"}}`,
		`{"type":"item.updated"}`, `{"type":"agent_message","message":"continuing"}`,
		`{"type":"event_msg","payload":{"type":"exec_command_begin"}}`,
		`{"type":"event_msg","payload":{"type":"mcp_tool_call_begin"}}`,
	} {
		t.Run(activity, func(t *testing.T) {
			state := streamState{}
			state.consume(`{"type":"turn.completed"}`)
			if state.observation != executil.CompletionPending || !state.terminal {
				t.Fatal("turn did not start grace")
			}
			progress, changed := state.consume(activity)
			if !changed || progress.FinalReceived || state.terminal || state.observation != executil.CompletionActive {
				t.Fatalf("activity did not cancel grace: %#v", state)
			}
			state.consume(`{"type":"task_complete","last_agent_message":"finished continuing"}`)
			if !state.terminal || state.turnComplete || state.message != "finished continuing" || state.observation != executil.CompletionPending {
				t.Fatal("later completion did not start fresh grace")
			}
		})
	}
}

func TestExplicitSessionCompletionIsNotDowngradedByTurnMarker(t *testing.T) {
	for _, final := range []string{
		`{"type":"task_complete"}`,
		`{"type":"item.completed","item":{"type":"agent_message","phase":"final_answer","text":"done"}}`,
	} {
		state := streamState{}
		state.consume(final)
		state.consume(`{"type":"turn.completed"}`)
		state.consume(`{"type":"turn.started"}`)
		if !state.terminal || state.turnComplete || state.observation != executil.CompletionUnchanged {
			t.Fatal("session completion was downgraded")
		}
	}
}

func TestTurnStartedRequiresStructuredTargetEvent(t *testing.T) {
	for _, test := range []struct {
		output   string
		started  bool
		capacity bool
	}{
		{"", false, false},
		{"codex startup failed", false, false},
		{`{"type":"thread.started","thread_id":"session"}`, true, false},
		{`{"type":"thread.started","thread_id":"session"}` + "\n" + `{"type":"turn.failed","error":{"message":"Selected model is at capacity"}}`, true, true},
	} {
		res := Result{Stdout: test.output}
		normalizeJSONResult(&res)
		if res.TurnStarted != test.started || res.CapacityExhausted != test.capacity {
			t.Fatalf("output %q result %#v", test.output, res)
		}
	}
}

func TestExecWithRunnerBuildsFullAccessResumeArgvOutsideAGitCheckout(t *testing.T) {
	stubLookPath(t)
	run := &testsupport.RecordingRunner{Result: Result{ExitCode: 0}}

	_, err := ExecWithRunner(context.Background(), run, Options{CWD: "/plain-folder", Prompt: "continue work", FullAccess: true, Resume: "019e6be9-b530-7ef3-96aa-989712db6ebb"})
	if err != nil {
		t.Fatal(err)
	}

	wantArgs := []string{
		"exec",
		"resume",
		"--json",
		"--skip-git-repo-check",
		"--dangerously-bypass-approvals-and-sandbox",
		"-c", `model_reasoning_effort="high"`,
		"-c", "agents.max_threads=12",
		"019e6be9-b530-7ef3-96aa-989712db6ebb",
		"-",
	}
	if !reflect.DeepEqual(run.Args, wantArgs) {
		t.Fatalf("args = %#v, want %#v", run.Args, wantArgs)
	}
}

func TestExecWithRunnerDisablesLoginShellWhenPathPrependActive(t *testing.T) {
	stubLookPath(t)
	ctx := executil.WithPathPrepend(context.Background(), []string{"/opt/shims"})
	for _, tc := range []struct {
		name string
		opts Options
	}{
		{"fresh-sandbox", Options{CWD: "/repo", Prompt: "do work"}},
		{"fresh-full-access", Options{CWD: "/repo", Prompt: "do work", FullAccess: true}},
		{"resume", Options{CWD: "/repo", Prompt: "continue", Resume: "session-1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := &testsupport.RecordingRunner{Result: Result{ExitCode: 0}}
			if _, err := ExecWithRunner(ctx, run, tc.opts); err != nil {
				t.Fatal(err)
			}
			found := false
			for i := 0; i+1 < len(run.Args); i++ {
				if run.Args[i] == "-c" && run.Args[i+1] == "allow_login_shell=false" {
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("missing -c allow_login_shell=false in %#v", run.Args)
			}
		})
	}
}
