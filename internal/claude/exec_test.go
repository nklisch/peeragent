package claude

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/nklisch/peeragent/internal/executil"
	"github.com/nklisch/peeragent/internal/testsupport"
)

func TestExecWithRunnerBuildsDefaultArgv(t *testing.T) {
	stubLookPath(t)
	run := &testsupport.RecordingRunner{Result: Result{ExitCode: 0, Stdout: "ok"}}

	result, err := ExecWithRunner(context.Background(), run, Options{CWD: "/repo", Prompt: "do work"})
	if err != nil {
		t.Fatal(err)
	}
	if result.Stdout != "ok" {
		t.Fatalf("Stdout = %q", result.Stdout)
	}

	wantArgs := []string{
		"--print",
		"--output-format", "json",
		"--add-dir", "/repo",
		"--permission-mode", "auto",
		"--effort", "xhigh",
		"do work",
	}
	if !reflect.DeepEqual(run.Args, wantArgs) {
		t.Fatalf("args = %#v, want %#v", run.Args, wantArgs)
	}
	if run.Name == "" {
		t.Fatal("expected claude path")
	}
}

func TestExecWithRunnerBuildsFullAccessHighEffortArgv(t *testing.T) {
	stubLookPath(t)
	run := &testsupport.RecordingRunner{Result: Result{ExitCode: 0}}

	_, err := ExecWithRunner(context.Background(), run, Options{CWD: "/repo", Prompt: "do work", FullAccess: true, Effort: "high"})
	if err != nil {
		t.Fatal(err)
	}

	wantArgs := []string{
		"--print",
		"--output-format", "json",
		"--add-dir", "/repo",
		"--dangerously-skip-permissions",
		"--effort", "high",
		"do work",
	}
	if !reflect.DeepEqual(run.Args, wantArgs) {
		t.Fatalf("args = %#v, want %#v", run.Args, wantArgs)
	}
}

func TestExecWithRunnerBuildsModelArgv(t *testing.T) {
	stubLookPath(t)
	run := &testsupport.RecordingRunner{Result: Result{ExitCode: 0}}

	_, err := ExecWithRunner(context.Background(), run, Options{CWD: "/repo", Prompt: "do work", Model: "fable"})
	if err != nil {
		t.Fatal(err)
	}

	wantArgs := []string{
		"--print",
		"--output-format", "json",
		"--add-dir", "/repo",
		"--permission-mode", "auto",
		"--model", "fable",
		"--effort", "xhigh",
		"do work",
	}
	if !reflect.DeepEqual(run.Args, wantArgs) {
		t.Fatalf("args = %#v, want %#v", run.Args, wantArgs)
	}
}

func TestExecWithRunnerBuildsResumeArgv(t *testing.T) {
	stubLookPath(t)
	run := &testsupport.RecordingRunner{Result: Result{ExitCode: 0}}

	_, err := ExecWithRunner(context.Background(), run, Options{CWD: "/repo", Prompt: "continue work", Resume: "session-1"})
	if err != nil {
		t.Fatal(err)
	}

	wantArgs := []string{
		"--print",
		"--output-format", "json",
		"--add-dir", "/repo",
		"--permission-mode", "auto",
		"--resume", "session-1",
		"--effort", "xhigh",
		"continue work",
	}
	if !reflect.DeepEqual(run.Args, wantArgs) {
		t.Fatalf("args = %#v, want %#v", run.Args, wantArgs)
	}
}

func TestExecWithRunnerNormalizesJSON(t *testing.T) {
	stubLookPath(t)
	run := &testsupport.RecordingRunner{Result: Result{ExitCode: 0, Stdout: `{"result":"done","session_id":"session-1"}`}}

	result, err := ExecWithRunner(context.Background(), run, Options{CWD: "/repo", Prompt: "do work"})
	if err != nil {
		t.Fatal(err)
	}
	if result.AgentSession != "session-1" {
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

func TestTurnStartedRequiresPrintEnvelope(t *testing.T) {
	for _, test := range []struct {
		output  string
		started bool
	}{{"", false}, {"startup failed", false}, {`{"session_id":"session","result":"answer"}`, true}} {
		res := Result{Stdout: test.output}
		normalizeJSONResult(&res)
		if res.TurnStarted != test.started {
			t.Fatalf("output %q started %t", test.output, res.TurnStarted)
		}
	}
}

const recordedClaudeJSONResult = `{"type":"result","subtype":"success","is_error":false,"duration_ms":2412,"duration_api_ms":1980,"num_turns":1,"result":"OK","session_id":"a514d69f-bdad-460f-84ac-e825d2a270da","total_cost_usd":0.0142,"usage":{"input_tokens":220,"cache_creation_input_tokens":450265,"cache_read_input_tokens":31484285,"output_tokens":163941,"output_tokens_details":{"thinking_tokens":90796},"service_tier":"standard"},"modelUsage":{"claude-fable-5-2":{"inputTokens":220,"outputTokens":163941,"cacheReadInputTokens":31484285,"cacheCreationInputTokens":450265,"costUSD":0.0142}}}`

func TestExecWithRunnerPreservesUsageAndWritesAgentLog(t *testing.T) {
	stubLookPath(t)
	jobDir := t.TempDir()
	ctx := executil.WithJobContext(context.Background(), "20261214T000000Z-12345678", jobDir)
	run := &testsupport.RecordingRunner{
		Result: Result{ExitCode: 0, Stdout: recordedClaudeJSONResult},
	}

	got, err := ExecWithRunner(ctx, run, Options{CWD: "/repo", Prompt: "Reply OK", Model: "fable"})
	if err != nil {
		t.Fatal(err)
	}
	if got.AgentSession != "a514d69f-bdad-460f-84ac-e825d2a270da" {
		t.Fatalf("AgentSession = %q", got.AgentSession)
	}
	if got.Stdout != "OK" || got.FinalMessage != "OK" {
		t.Fatalf("Stdout=%q FinalMessage=%q, want OK", got.Stdout, got.FinalMessage)
	}
	wantUsage := &executil.TokenUsage{
		InputTokens:              220,
		CacheCreationInputTokens: 450265,
		CacheReadInputTokens:     31484285,
		OutputTokens:             163941,
	}
	if !reflect.DeepEqual(got.Usage, wantUsage) {
		t.Fatalf("Usage = %#v, want %#v", got.Usage, wantUsage)
	}
	if got.RawStdout != recordedClaudeJSONResult {
		t.Fatalf("RawStdout = %q, want recorded envelope", got.RawStdout)
	}
	wantLog := filepath.Join(jobDir, "claude-1.log")
	if got.AgentLogPath != wantLog {
		t.Fatalf("AgentLogPath = %q, want %q", got.AgentLogPath, wantLog)
	}
	data, err := os.ReadFile(got.AgentLogPath)
	if err != nil {
		t.Fatalf("read agent log: %v", err)
	}
	var logged struct {
		SessionID string               `json:"session_id"`
		Usage     *executil.TokenUsage `json:"usage"`
	}
	if err := json.Unmarshal(data, &logged); err != nil {
		t.Fatalf("decode agent log JSON: %v\n%s", err, data)
	}
	if logged.SessionID != "a514d69f-bdad-460f-84ac-e825d2a270da" || !reflect.DeepEqual(logged.Usage, wantUsage) {
		t.Fatalf("logged = %#v, want usage %#v", logged, wantUsage)
	}
}

func TestExecWithRunnerSkipsAgentLogWhenJobDirMissing(t *testing.T) {
	stubLookPath(t)
	missingDir := filepath.Join(t.TempDir(), "removed-job")
	ctx := executil.WithJobContext(context.Background(), "20261214T000000Z-12345678", missingDir)
	run := &testsupport.RecordingRunner{
		Result: Result{ExitCode: 0, Stdout: recordedClaudeJSONResult},
	}

	got, err := ExecWithRunner(ctx, run, Options{CWD: "/repo", Prompt: "Reply OK"})
	if err != nil {
		t.Fatal(err)
	}
	if got.AgentLogPath != "" {
		t.Fatalf("AgentLogPath = %q, want empty when job dir is missing", got.AgentLogPath)
	}
	if _, err := os.Stat(missingDir); !os.IsNotExist(err) {
		t.Fatalf("missing job dir should not be recreated: %v", err)
	}
	if got.Usage == nil || got.Usage.OutputTokens != 163941 {
		t.Fatalf("Usage = %#v, want preserved usage even without job dir", got.Usage)
	}
}

func TestExecWithRunnerLeavesUsageNilWhenAbsent(t *testing.T) {
	stubLookPath(t)
	run := &testsupport.RecordingRunner{
		Result: Result{ExitCode: 0, Stdout: `{"result":"done","session_id":"session-1"}`},
	}

	got, err := ExecWithRunner(context.Background(), run, Options{CWD: "/repo", Prompt: "do work"})
	if err != nil {
		t.Fatal(err)
	}
	if got.Usage != nil {
		t.Fatalf("Usage = %#v, want nil", got.Usage)
	}
}

func TestGatewayUsageScope(t *testing.T) {
	for _, tc := range []struct{ raw, scope, group string }{
		{`{"is_error":true,"result":"API Error: 429 Claude gateway: pool usage limit (fable)"}`, "pool", "fable"},
		{`{"is_error":true,"result":"Claude gateway: account usage limit (claude)"}`, "account", "claude"},
		{`{"result":"Claude gateway: pool usage limit (fable)"}`, "", ""},
	} {
		r := Result{Stdout: tc.raw}
		normalizeJSONResult(&r)
		if r.UsageScope != tc.scope || r.UsageGroup != tc.group || r.UsageLimited != (tc.scope != "") {
			t.Fatal(r)
		}
	}
}

func TestWriteClaudeEnvFilePrependsPathAndChainsPrior(t *testing.T) {
	prior := filepath.Join(t.TempDir(), "prior.sh")
	path, err := writeClaudeEnvFile([]string{"/opt/heavy/shims", "/opt/more's"}, prior)
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(path)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	body := string(data)
	if !strings.Contains(body, ". '"+prior+"'") {
		t.Fatalf("missing prior CLAUDE_ENV_FILE sourcing in %q", body)
	}
	if !strings.Contains(body, `export PATH='/opt/heavy/shims:/opt/more'\''s':"$PATH"`) {
		t.Fatalf("missing escaped PATH prepend in %q", body)
	}
}
