package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/nklisch/peeragent/internal/jobs"
	"github.com/nklisch/peeragent/internal/result"
)

func TestResumeOptionsCLI(t *testing.T) {
	cwd, record := fakeCodexEnvironment(t)
	t.Setenv("PEERAGENT_FAKE_MODE", "messaging") // Always succeeds, including the first turn.
	first := cliResult(t, cwd, "--agent", "codex", "--model", "luna", "--effort", "xhigh", "work")
	if first.Metadata.AgentSession != "fake-session" {
		t.Fatalf("initial session = %#v", first.Metadata)
	}
	for _, tc := range []struct {
		name, session, model, effort string
		flags                        []string
		async, warning               bool
	}{
		{"inherit-blocking", "fake-session", "gpt-6-luna", "xhigh", nil, false, false},
		{"override-effort-async", "fake-session", "gpt-6-luna", "high", []string{"--effort", "high"}, true, false},
		{"inherit-most-recent", "fake-session", "gpt-6-luna", "high", nil, true, false},
		{"override-model-blocking", "fake-session", "gpt-6.3-astra", "high", []string{"--model", "astra"}, false, false},
		{"inherit-updated-model", "fake-session", "gpt-6.3-astra", "high", nil, true, false},
		{"unknown-named-agent-and-model", "another-unknown", "gpt-6.2-sol", "high", []string{"--agent", "codex", "--model", "sol"}, true, true},
		{"unknown-explicit-options", "third-unknown", "gpt-6.2-sol", "medium", []string{"--agent", "codex", "--model", "sol", "--effort", "medium"}, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := append([]string{"--resume", tc.session, "continue"}, tc.flags...)
			if tc.async {
				args = append(args, "--async")
			}
			// Lookup from another directory exercises the session index. Unknown
			// sessions have no index and use this directory as today's fallback.
			launched := cliResult(t, t.TempDir(), args...)
			assertMetadata := func(res result.Result) {
				t.Helper()
				if res.Metadata.Model != tc.model || res.Metadata.Effort != tc.effort || (res.Metadata.ResumeWarning != "") != tc.warning {
					t.Fatalf("metadata = %#v; want model %q, effort %q, warning %t", res.Metadata, tc.model, tc.effort, tc.warning)
				}
				if tc.warning && !strings.Contains(res.Metadata.ResumeWarning, "current default") {
					t.Fatalf("fallback note = %q", res.Metadata.ResumeWarning)
				}
			}
			assertMetadata(launched)
			if tc.async {
				assertMetadata(cliResult(t, cwd, "--wait", launched.Metadata.JobID))
			}
			assertMetadata(cliResult(t, cwd, "--status", launched.Metadata.JobID))
			job, err := jobs.NewStore(launched.Metadata.CWD).Load(launched.Metadata.JobID)
			if err != nil || job.Spec.Model != tc.model || job.Spec.Effort != tc.effort || (job.ResumeWarning != "") != tc.warning {
				t.Fatalf("saved job = %#v, %v", job, err)
			}
			data, err := os.ReadFile(record)
			if err != nil {
				t.Fatal(err)
			}
			var calls []struct{ Args []string }
			if err := json.Unmarshal(data, &calls); err != nil || len(calls) == 0 {
				t.Fatalf("calls = %s, %v", data, err)
			}
			argv := strings.Join(calls[len(calls)-1].Args, " ")
			if !strings.Contains(argv, "resume --json") || !strings.Contains(argv, tc.session) || !strings.Contains(argv, `model_reasoning_effort="`+tc.effort+`"`) {
				t.Fatalf("resume arguments = %s", argv)
			}
			if tc.model != "" && !strings.Contains(argv, "--model "+tc.model) || tc.model == "" && strings.Contains(argv, "--model") {
				t.Fatalf("model arguments = %s", argv)
			}
		})
	}
}

// A resume whose earlier job is not found, and that does not name both its
// agent and model, starts nothing: it exits 2 saying the session was not found.
func TestAResumeOfAnUnknownSessionStartsNothing(t *testing.T) {
	cwd, record := fakeCodexEnvironment(t)
	for _, flags := range [][]string{nil, {"--async"}, {"--model", "neon", "--async"}, {"--agent", "gemini", "--async"}} {
		args := append([]string{"--resume", "unknown-gemini-session", "continue"}, flags...)
		out, diagnostic, err := controlOutput(t, cwd, args...)
		exit, ok := err.(*exec.ExitError)
		if !ok || exit.ExitCode() != 2 {
			t.Fatalf("%q: exit %v\n%s%s", args, err, out, diagnostic)
		}
		res := decodeResult(t, []byte(out))
		if res.Metadata.JobID != "" || !strings.Contains(res.Summary, "no earlier job was found for session unknown-gemini-session") || !strings.Contains(res.Summary, "--model") {
			t.Fatalf("%q: %#v", args, res)
		}
	}
	if ids, err := jobs.NewStore(cwd).ListIDs(); err != nil || len(ids) != 0 {
		t.Fatalf("jobs started: %v %v", ids, err)
	}
	if data, err := os.ReadFile(record); err == nil && len(strings.TrimSpace(string(data))) > 2 {
		t.Fatalf("an agent ran: %s", data)
	}
}

// A resume that names no access mode runs with the access of the session's
// latest job, read from its record or, once its worktree is removed, from the
// per-user index; --sandbox and --full-access override it.
func TestAResumeKeepsTheLatestJobsAccess(t *testing.T) {
	_, record := fakeCodexEnvironment(t)
	t.Setenv("PEERAGENT_FAKE_MODE", "messaging")
	first, replacement := t.TempDir(), t.TempDir()
	if res := cliResult(t, first, "--agent", "codex", "--model", "terra", "--full-access", "work"); res.Metadata.Access != "full-access" {
		t.Fatalf("first job access = %q", res.Metadata.Access)
	}
	for _, step := range []struct {
		name, cwd, access string
		flags             []string
	}{
		{"keeps full access", first, "full-access", nil},
		{"sandbox overrides", first, "default", []string{"--sandbox"}},
		{"keeps the sandbox it was last given", first, "default", nil},
		{"full access overrides", first, "full-access", []string{"--full-access"}},
		{"keeps full access from the index once the worktree is gone", replacement, "full-access", nil},
	} {
		if step.cwd == replacement {
			if err := os.RemoveAll(first); err != nil {
				t.Fatal(err)
			}
		}
		res := cliResult(t, step.cwd, append([]string{"--resume", "fake-session", "--cwd", step.cwd, "continue"}, step.flags...)...)
		if res.Status != result.StatusSuccess || res.Metadata.Access != step.access {
			t.Fatalf("%s: status %s, access %q; want %q", step.name, res.Status, res.Metadata.Access, step.access)
		}
		job, err := jobs.NewStore(step.cwd).Load(res.Metadata.JobID)
		if err != nil || job.Spec.Access != step.access || job.Spec.FullAccess != (step.access == "full-access") {
			t.Fatalf("%s: saved spec %#v, %v", step.name, job.Spec, err)
		}
		data, err := os.ReadFile(record)
		if err != nil {
			t.Fatal(err)
		}
		var calls []struct{ Args []string }
		if err := json.Unmarshal(data, &calls); err != nil || len(calls) == 0 {
			t.Fatalf("calls = %s, %v", data, err)
		}
		argv := strings.Join(calls[len(calls)-1].Args, " ")
		if strings.Contains(argv, "--dangerously-bypass-approvals-and-sandbox") != (step.access == "full-access") {
			t.Fatalf("%s: codex arguments %s", step.name, argv)
		}
	}
}
