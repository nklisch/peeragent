package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nklisch/peeragent/internal/jobs"
	"github.com/nklisch/peeragent/internal/result"
	"github.com/nklisch/peeragent/internal/testsupport/fakeagy"
)

// fakeAgyEnvironment puts a copy of the test binary on PATH as agy, serving
// ACP from script; it returns the job directory and the fake's record.
func fakeAgyEnvironment(t *testing.T, script fakeagy.Script) (string, string) {
	t.Helper()
	cwd, _ := fakeCodexEnvironment(t)
	name := "agy"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	content, err := os.ReadFile(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cwd, "bin", name), content, 0o755); err != nil {
		t.Fatal(err)
	}
	// Windows refuses Gemini jobs unless told otherwise. The override is safe
	// for jobs that end on their own; a test that cancels a job needs its
	// process group and is built on Unix only.
	t.Setenv("PEERAGENT_GEMINI_ON_WINDOWS", "1")
	return cwd, fakeagy.Use(t, cwd, script)
}

func geminiJob(t *testing.T, cwd string, args ...string) result.Result {
	t.Helper()
	launched := cliResult(t, cwd, append([]string{"--async", "--agent", "gemini", "--model", "neon"}, args...)...)
	return cliResult(t, cwd, "--wait", launched.Metadata.JobID)
}

func methods(entries []fakeagy.Entry) []string {
	var out []string
	for _, entry := range entries {
		if entry.Method != "" {
			out = append(out, entry.Method)
		}
	}
	return out
}

func sent(t *testing.T, entries []fakeagy.Entry, method string) map[string]any {
	t.Helper()
	for _, entry := range entries {
		if entry.Method == method {
			var params map[string]any
			if err := json.Unmarshal(entry.Params, &params); err != nil {
				t.Fatal(err)
			}
			return params
		}
	}
	t.Fatalf("%s never sent: %v", method, methods(entries))
	return nil
}

func TestGeminiTurnRunsOverACP(t *testing.T) {
	const task = "a task that never reaches argv"
	cwd, record := fakeAgyEnvironment(t, fakeagy.Script{Updates: []map[string]any{
		fakeagy.Text("Reading the tree."), fakeagy.Tool("Read file"), fakeagy.Text("All "), fakeagy.Text("done."),
	}})
	res := geminiJob(t, cwd, "--model", "carbon", "--effort", "low", task)
	if res.Status != result.StatusSuccess || finalMessage(res) != "All done." || res.Metadata.AgentSession != "acp-session-1" {
		t.Fatalf("result: status=%s final=%q session=%q summary=%q", res.Status, finalMessage(res), res.Metadata.AgentSession, res.Summary)
	}
	job, err := jobs.NewStore(cwd).Load(res.Metadata.JobID)
	if err != nil {
		t.Fatal(err)
	}
	if res.Metadata.AgentLogPath != filepath.Join(filepath.Dir(job.LogPath), "agy-acp-1.log") {
		t.Fatalf("agent log path %q", res.Metadata.AgentLogPath)
	}

	entries := fakeagy.Read(t, record)
	start := entries[0]
	want := []string{"acp", "--log-file", res.Metadata.AgentLogPath, "--sandbox", "--dangerously-skip-permissions", "--add-dir", cwd}
	if !slices.Equal(start.Args, want) || start.JobID != job.ID {
		t.Fatalf("agy started with %q job %q, want %q job %q", start.Args, start.JobID, want, job.ID)
	}
	for _, arg := range start.Args {
		if strings.Contains(arg, task) {
			t.Fatalf("the prompt reached argv: %q", start.Args)
		}
	}
	if got := methods(entries); !slices.Equal(got, []string{"initialize", "session/new", "session/set_mode", "session/set_config_option", "session/set_config_option", "session/prompt"}) {
		t.Fatalf("methods %v", got)
	}
	if client := sent(t, entries, "initialize")["clientInfo"].(map[string]any); client["name"] != "peeragent" {
		t.Fatalf("client info %v", client)
	}
	if mode := sent(t, entries, "session/set_mode")["modeId"]; mode != "accept-edits" {
		t.Fatalf("mode %v", mode)
	}
	var chosen []string
	for _, entry := range entries {
		if entry.Method == "session/set_config_option" {
			var params struct{ ConfigID, Value string }
			_ = json.Unmarshal(entry.Params, &params)
			chosen = append(chosen, params.ConfigID+"="+params.Value)
		}
	}
	if !slices.Equal(chosen, []string{"model=gemini-4-carbon", "thought_level=low"}) {
		t.Fatalf("config options %v", chosen)
	}
	prompt, _ := json.Marshal(sent(t, entries, "session/prompt")["prompt"])
	if !strings.Contains(string(prompt), task) {
		t.Fatalf("prompt %s", prompt)
	}
	events, err := os.ReadFile(job.LogPath)
	if err != nil || !strings.Contains(string(events), `"event":"tool:Read file"`) || !strings.Contains(string(events), `"event":"session"`) {
		t.Fatalf("progress events %s %v", events, err)
	}
}

// overloaded is a busy stop as agy 1.5.21 streams and logs it.
const (
	overloaded    = "The model is overloaded. Please try again later."
	overloadedLog = "transport error (Unavailable, HTTP 503): " + overloaded + ": UNAVAILABLE (code 503): " + overloaded
)

func TestGeminiTurnEndingInAnErrorIsNotASuccess(t *testing.T) {
	for _, tc := range []struct {
		name   string
		script fakeagy.Script
		status result.Status
	}{
		{"after a tool call", fakeagy.Script{Updates: []map[string]any{
			fakeagy.Text("Reading the tree."), fakeagy.Tool("Read file"), fakeagy.Text("All done."),
		}, Stop: overloaded, StopLog: overloadedLog}, result.StatusCapacity},
		// The report follows the agent's words in chunks, as it streams.
		{"split after words", fakeagy.Script{Updates: []map[string]any{fakeagy.Text("Let me look.")}, Stop: overloaded, StopLog: overloadedLog, SplitStop: true}, result.StatusCapacity},
		// agy 1.5's other stops, in its own words: each is a stop, never a success.
		{"low credits", fakeagy.Script{Stop: "Your AI credits balance is too low to continue."}, result.StatusUsageLimited},
		{"verification", fakeagy.Script{Stop: "Verify your account to continue."}, result.StatusAuthRequired},
		{"login", fakeagy.Script{Stop: "Login required"}, result.StatusAuthRequired},
		{"broken conversation", fakeagy.Script{Stop: "messages.1.content.0.thinking.signature: Field required"}, result.StatusFailed},
		// Negative control: the same words as the agent's own reply, with the
		// usage a finished turn reports and nothing in agy's log, are a reply.
		{"the agent's own words", fakeagy.Script{Reply: "\n⚠ " + overloaded + "\n"}, result.StatusSuccess},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cwd, _ := fakeAgyEnvironment(t, tc.script)
			res := geminiJob(t, cwd, "work")
			if res.Status != tc.status || (tc.status == result.StatusSuccess) != (res.FinalMessage != nil) {
				t.Fatalf("status=%s final=%q summary=%q", res.Status, finalMessage(res), res.Summary)
			}
			if tc.status != result.StatusSuccess && strings.Contains(res.Summary, "Codex") {
				t.Fatalf("a Gemini stop speaks of Codex: %q", res.Summary)
			}
		})
	}
}

// thirdPartyQuota is the Opus quota stop agy 1.5.21 streamed in a real run.
const thirdPartyQuota = "Third-party quota reached. Please switch to Gemini models or upgrade your subscription to increase your limits. Resets in 123h22m24s."

func TestGeminiQuotaStopNamesTheReset(t *testing.T) {
	const quota = "RESOURCE_EXHAUSTED (code 429): Individual quota reached. Please upgrade your subscription to increase your limits. Resets in 4m42s."
	for _, tc := range []struct {
		name   string
		script fakeagy.Script
		status result.Status
		resets time.Duration
	}{
		{"in the reply", fakeagy.Script{StopReason: "refusal", Reply: quota}, result.StatusUsageLimited, 4*time.Minute + 42*time.Second},
		// An Opus stop as agy 1.5.21 streams it: its own words, then end_turn.
		{"as agy streams it", fakeagy.Script{Stop: thirdPartyQuota, StopLog: "transport error (ResourceExhausted, HTTP 429): " + thirdPartyQuota + ": RESOURCE_EXHAUSTED (code 429): " + thirdPartyQuota}, result.StatusUsageLimited, 123*time.Hour + 22*time.Minute + 24*time.Second},
		{"in the log", fakeagy.Script{StopReason: "refusal", Log: "E1201 agent executor error: Individual quota reached. Resets in 2h0m1s.\n"}, result.StatusUsageLimited, 2*time.Hour + time.Second},
		{"nowhere", fakeagy.Script{StopReason: "refusal"}, result.StatusUsageLimited, time.Hour},
		// Negative control: a 429 without a quota reason is the service being busy.
		{"rate limit", fakeagy.Script{Stop: "Resource has been exhausted (e.g. check quota).", StopLog: "transport error (ResourceExhausted, HTTP 429): Resource has been exhausted (e.g. check quota).: RESOURCE_EXHAUSTED (code 429): Resource has been exhausted (e.g. check quota)."}, result.StatusCapacity, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cwd, _ := fakeAgyEnvironment(t, tc.script)
			res := geminiJob(t, cwd, "work")
			if res.Status != tc.status {
				t.Fatalf("status=%s summary=%q", res.Status, res.Summary)
			}
			if tc.resets == 0 {
				if res.Metadata.UsageResetsAt != nil {
					t.Fatalf("busy stop named a reset: %v", res.Metadata.UsageResetsAt)
				}
				return
			}
			at := res.Metadata.UsageResetsAt
			if at == nil || at.Sub(time.Now().Add(tc.resets)).Abs() > time.Minute {
				t.Fatalf("usage_resets_at %v, want about %s from now", at, tc.resets)
			}
		})
	}
}

func TestGeminiSignInStops(t *testing.T) {
	signIn := &fakeagy.RPCError{Code: -32000, Message: "Authentication required"}
	for _, tc := range []struct {
		name   string
		script fakeagy.Script
	}{
		{"at session/new", fakeagy.Script{NewError: signIn}},
		{"at session/prompt", fakeagy.Script{PromptError: signIn}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cwd, _ := fakeAgyEnvironment(t, tc.script)
			res := geminiJob(t, cwd, "work")
			if res.Status != result.StatusAuthRequired {
				t.Fatalf("status=%s summary=%q", res.Status, res.Summary)
			}
		})
	}
}

func TestGeminiResumeUsesSessionResumeThenLoad(t *testing.T) {
	for _, tc := range []struct {
		name   string
		script fakeagy.Script
		method string
	}{
		{"resume", fakeagy.Script{Reply: "continued"}, "session/resume"},
		{"load when resume fails", fakeagy.Script{Reply: "continued", ResumeError: &fakeagy.RPCError{Code: -32603, Message: "Failed to read session print-session; retry, or load it with session/load"}}, "session/load"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cwd, record := fakeAgyEnvironment(t, tc.script)
			registerResumeSession(t, "gemini", "print-session", cwd)
			res := geminiJob(t, cwd, "--resume", "print-session", "continue")
			// A loaded session's replayed history is not this turn's reply.
			if res.Status != result.StatusSuccess || finalMessage(res) != "continued" || res.Metadata.AgentSession != "print-session" {
				t.Fatalf("status=%s final=%q session=%q", res.Status, finalMessage(res), res.Metadata.AgentSession)
			}
			if got := sent(t, fakeagy.Read(t, record), tc.method)["sessionId"]; got != "print-session" {
				t.Fatalf("%s session %v", tc.method, got)
			}
		})
	}
}

func TestGeminiResultsKeepAccountDataOut(t *testing.T) {
	const (
		address   = "marker.account@example.com"
		token     = "ya29.MARKERtokenMARKERtoken0123456789"
		challenge = "plt=MARKERchallenge"
	)
	stop := "Verify your account " + address + " to continue."
	cwd, _ := fakeAgyEnvironment(t, fakeagy.Script{
		Stop:    stop,
		StopLog: `PERMISSION_DENIED (code 403): ` + stop + ` {"validation_url":"https://` + address + `@accounts.google.com/v3/signin/continue?` + challenge + `\u0026flowName=x"}`,
		Stderr:  "I1201 server_oauth.go:221] applyAuthResult: email=" + address + "\nAuthorization: Bearer " + token + "\n",
		Log:     "I1201 server_oauth.go:221] applyAuthResult: email=" + address + ", authMethod=consumer\n",
	})
	launched := cliResult(t, cwd, "--async", "--agent", "gemini", "--model", "neon", "work")
	res := cliResult(t, cwd, "--wait", launched.Metadata.JobID)
	if res.Status != result.StatusAuthRequired {
		t.Fatalf("status=%s summary=%q", res.Status, res.Summary)
	}
	text := runCLIOutput(t, cwd, "--text", "--result", launched.Metadata.JobID)
	job, err := jobs.NewStore(cwd).Load(launched.Metadata.JobID)
	if err != nil {
		t.Fatal(err)
	}
	stored, err := os.ReadFile(job.ResultPath)
	if err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(res)
	for _, shown := range []string{string(data), text, string(stored)} {
		for _, secret := range []string{address, token, challenge, "MARKER"} {
			if strings.Contains(shown, secret) {
				t.Fatalf("a result shows %q:\n%s", secret, shown)
			}
		}
	}
	// The raw stream is kept, privately.
	if runtime.GOOS != "windows" {
		info, err := os.Stat(res.Metadata.LogPath)
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("transcript %s: %v %v", res.Metadata.LogPath, info, err)
		}
	}
}

func TestGeminiOutputLimitResumesUnderGemini(t *testing.T) {
	cwd, _ := fakeAgyEnvironment(t, fakeagy.Script{Reply: "partial", StopReason: "max_tokens"})
	res := geminiJob(t, cwd, "work")
	if res.Status != result.StatusOutputLimit || !strings.Contains(res.Summary, "peeragent --agent gemini --resume acp-session-1") || strings.Contains(res.Summary, "Codex") {
		t.Fatalf("status=%s summary=%q", res.Status, res.Summary)
	}
}
