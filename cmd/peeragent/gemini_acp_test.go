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
	return cwd, fakeagy.Use(t, cwd, script)
}

func geminiJob(t *testing.T, cwd string, args ...string) result.Result {
	t.Helper()
	launched := cliResult(t, cwd, append([]string{"--async", "--agent", "gemini"}, args...)...)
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

func TestGeminiTurnEndingInAnErrorIsNotASuccess(t *testing.T) {
	cwd, _ := fakeAgyEnvironment(t, fakeagy.Script{Updates: []map[string]any{
		fakeagy.Text("Reading the tree."), fakeagy.Tool("Read file"), fakeagy.Text("All done."),
		fakeagy.Text("UNAVAILABLE (code 503): The model is overloaded. Please try again later."),
	}})
	res := geminiJob(t, cwd, "work")
	if res.Status != result.StatusCapacity || res.FinalMessage != nil {
		t.Fatalf("status=%s final=%q", res.Status, finalMessage(res))
	}
}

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
		{"as agy streams it", fakeagy.Script{Reply: "\n⚠ Third-party quota reached. Please switch to Gemini models or upgrade your subscription to increase your limits. Resets in 123h22m24s.\n"}, result.StatusUsageLimited, 123*time.Hour + 22*time.Minute + 24*time.Second},
		{"in the log", fakeagy.Script{StopReason: "refusal", Log: "E1201 agent executor error: Individual quota reached. Resets in 2h0m1s.\n"}, result.StatusUsageLimited, 2*time.Hour + time.Second},
		{"nowhere", fakeagy.Script{StopReason: "refusal"}, result.StatusUsageLimited, time.Hour},
		// Negative control: a 429 without a quota reason is the service being busy.
		{"rate limit", fakeagy.Script{Reply: "RESOURCE_EXHAUSTED (code 429): Resource has been exhausted (e.g. check quota)."}, result.StatusCapacity, 0},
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

func TestGeminiCancelReachesSessionCancel(t *testing.T) {
	cwd, record := fakeAgyEnvironment(t, fakeagy.Script{HoldPrompt: true, Updates: []map[string]any{fakeagy.Text("Starting."), fakeagy.Tool("Run tests")}})
	launched := cliResult(t, cwd, "--async", "--agent", "gemini", "work")
	id := launched.Metadata.JobID
	store := jobs.NewStore(cwd)
	job, err := store.Load(id)
	if err != nil {
		t.Fatal(err)
	}
	// The session and the running tool reach --status while the turn runs.
	observed := waitForObservation(t, cwd, id, "--status", func(res result.Result) bool {
		progress, _ := jobs.ReadProgress(job.LogPath)
		return res.Metadata.AgentSession == "acp-session-1" && progress.Event == "tool:Run tests"
	})
	if observed.Status != result.StatusRunning || observed.Metadata.LastMessage != "Starting." {
		t.Fatalf("status while running: %#v", observed)
	}
	cliResultTell(t, cwd, id, "a reply for the running job")
	cancelled := cliResult(t, cwd, "--cancel", id)
	if cancelled.Status != result.StatusCancelled {
		t.Fatalf("cancel: %#v", cancelled)
	}
	entries := fakeagy.Read(t, record)
	if got := sent(t, entries, "session/cancel")["sessionId"]; got != "acp-session-1" {
		t.Fatalf("session/cancel for %v", got)
	}
	if entries[0].JobID != id {
		t.Fatalf("agy ran without its job identity: %q", entries[0].JobID)
	}
	assertAgentGone(t, entries[0].PID)

	// The reply nobody read reaches the session's next prompt.
	fakeagy.Use(t, cwd, fakeagy.Script{Reply: "resumed"})
	resumed := geminiJob(t, cwd, "--resume", "acp-session-1", "carry on")
	if resumed.Status != result.StatusSuccess || finalMessage(resumed) != "resumed" {
		t.Fatalf("resume after cancel: status=%s final=%q", resumed.Status, finalMessage(resumed))
	}
	entries = fakeagy.Read(t, record)
	var prompt []byte
	for _, entry := range entries {
		if entry.Method == "session/prompt" {
			prompt = entry.Params
		}
	}
	if !strings.Contains(string(prompt), "a reply for the running job") || !strings.Contains(string(prompt), "carry on") {
		t.Fatalf("resumed prompt %s", prompt)
	}
}
