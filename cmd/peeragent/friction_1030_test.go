package main

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nklisch/peeragent/internal/app"
	"github.com/nklisch/peeragent/internal/jobs"
	"github.com/nklisch/peeragent/internal/result"
)

func TestFrictionRetryOutcomes(t *testing.T) {
	for _, tc := range []struct {
		mode   string
		status result.Status
		calls  int
		reason string
	}{
		{"friction-usage", result.StatusUsageLimited, 1, "You’ve hit your usage limit. Visit https://chatgpt.com/settings/usage to purchase more credits or try again at Nov 3rd, 2026 11:48 PM."},
		{"friction-capacity-usage", result.StatusUsageLimited, 2, "You’ve hit your usage limit. Visit https://chatgpt.com/settings/usage to purchase more credits or try again at Nov 3rd, 2026 11:48 PM."},
		{"friction-capacity-always", result.StatusCapacity, 4, "Selected model is at capacity. Please try a different model."},
		{"friction-capacity-resumes", result.StatusSuccess, 4, ""},
		{"friction-last-error", result.StatusFailed, 1, "last error"},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			cwd, record := fakeCodexEnvironment(t)
			t.Setenv("PEERAGENT_FAKE_MODE", tc.mode)
			var launched result.Result
			other := t.TempDir()
			if !t.Run("owned worker", func(t *testing.T) {
				launched = cliResult(t, cwd, "--async", "--agent", "codex", "--model", "terra", "--retry-capacity", "3", "--capacity-backoff", "1ms", "work")

				for _, command := range []string{"--wait", "--status", "--result"} {
					got := cliResult(t, other, command, launched.Metadata.JobID)
					if got.Status != tc.status || got.FailureReason != tc.reason {
						t.Fatalf("%s: %#v", command, got)
					}
					if tc.status == result.StatusUsageLimited && (!strings.Contains(got.Summary, tc.reason) || got.FinalMessage != nil) {
						t.Fatalf("usage stop hidden: %#v", got)
					}
					if tc.status == result.StatusUsageLimited {
						out, diagnostic, err := controlOutput(t, other, command, launched.Metadata.JobID, "--text")
						if err != nil || !strings.Contains(out, tc.reason) || !strings.Contains(out, "not retried by --retry-capacity; usage limits clear at the reset or on an account switch") {
							t.Fatalf("%s text: %q %q %v", command, out, diagnostic, err)
						}
					}
				}
				terminal := cliResult(t, other, "--result", launched.Metadata.JobID)
				if terminal.Metadata.CapacityRetries != tc.calls-1 {
					t.Fatalf("retry count: %#v", terminal)
				}
				var calls []struct {
					Args []string
					CWD  string
				}
				data, err := os.ReadFile(record)
				if err != nil {
					t.Fatal(err)
				}
				if err := json.Unmarshal(data, &calls); err != nil {
					t.Fatal(err)
				}
				if len(calls) != tc.calls {
					t.Fatalf("attempts: %s", data)
				}
				for _, call := range calls[1:] {
					if !strings.Contains(strings.Join(call.Args, " "), "exec resume --json") || !strings.Contains(strings.Join(call.Args, " "), "fake-session") {
						t.Fatalf("retry lost session: %#v", call)
					}
				}
			}) {
				return
			}
			// Retained metadata must preserve the diagnostic even when local records
			// and the richer archived result are no longer available.
			if err := os.RemoveAll(filepath.Join(jobs.NewStore(cwd).Root, launched.Metadata.JobID)); err != nil {
				t.Fatal(err)
			}
			if err := os.RemoveAll(filepath.Join(os.Getenv("PEERAGENT_STATE_DIR"), "index", "results")); err != nil {
				t.Fatal(err)
			}
			got := cliResult(t, other, "--result", launched.Metadata.JobID)
			if got.Status != tc.status || got.FailureReason != tc.reason || !got.Metadata.IndexedOnly {
				t.Fatalf("indexed diagnostic: %#v", got)
			}
		})
	}
}

// Controls and resume read existing Git-admin and worktree-local jobs in place.
// New workspace-write Codex jobs use a folder outside the checkout.
func TestGitJobStorageControls(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		name := "git-directory"
		if legacy {
			name = "legacy-directory"
		}
		t.Run(name, func(t *testing.T) {
			cwd, _ := fakeCodexEnvironment(t)
			cmd := exec.Command("git", "init", "--quiet", cwd)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("git init: %v %s", err, out)
			}
			store := jobs.Store{Root: filepath.Join(cwd, ".git", "peeragent", "jobs")}
			if legacy {
				store = jobs.Store{Root: filepath.Join(cwd, ".peeragent", "jobs")}
			}
			job, err := store.Create(cwd, jobs.ExecSpec{Agent: "codex", Model: "gpt-6-astra", Effort: "xhigh", Resume: "fake-session"}, "prior task")
			if err != nil {
				t.Fatal(err)
			}
			if err := jobs.IndexJob(job.ID, cwd); err != nil {
				t.Fatal(err)
			}
			if err := jobs.IndexSession("codex", "fake-session", cwd); err != nil {
				t.Fatal(err)
			}
			caller := t.TempDir()
			cliResultTell(t, caller, job.ID, "retained reply")
			for _, args := range [][]string{{"messages", job.ID}, {"messages", job.ID, "--cwd", cwd}} {
				out, diagnostic, err := controlOutput(t, caller, args...)
				if err != nil || !strings.Contains(out, "retained reply") {
					t.Fatalf("messages: %s %s %v", out, diagnostic, err)
				}
			}
			status := cliResult(t, caller, "--status", job.ID)
			if status.Status != result.StatusRunning || status.Metadata.InboxUnread != 1 {
				t.Fatalf("running job: %#v", status)
			}
			if err := app.FinishJob(jobs.NewStore(cwd), job, result.Result{Status: result.StatusSuccess, Summary: "prior result", Metadata: result.Metadata{AgentSession: "fake-session"}}); err != nil {
				t.Fatal(err)
			}
			for _, flag := range []string{"--status", "--result", "--wait"} {
				for _, extra := range [][]string{nil, {"--cwd", cwd}} {
					// The retained reply was never read: --wait exits ExitUnread.
					out, diagnostic, err := controlOutput(t, caller, append([]string{flag, job.ID}, extra...)...)
					if exit, ok := err.(*exec.ExitError); (flag == "--wait") != (ok && exit.ExitCode() == result.ExitUnread) || (err != nil && flag != "--wait") {
						t.Fatalf("%s exit: %v %s", flag, err, diagnostic)
					}
					got := decodeResult(t, []byte(out))
					if got.Status != result.StatusSuccess || got.Metadata.CWD != cwd {
						t.Fatalf("%s: %#v", flag, got)
					}
					if flag != "--status" && (!strings.HasSuffix(got.Summary, "\nprior result") || len(got.Conversation) != 1) {
						t.Fatalf("result: %#v", got)
					}
				}
			}
			for _, args := range [][]string{{"--jobs", "--cwd", cwd}, {"--jobs", "--all"}} {
				out, diagnostic, err := controlOutput(t, caller, args...)
				rows := decodeJobLines(t, out)
				if err != nil || len(rows) != 1 || rows[0].JobID != job.ID {
					t.Fatalf("listing: %s %s %v", out, diagnostic, err)
				}
			}
			t.Setenv("PEERAGENT_FAKE_MODE", "friction-success")
			resumed := cliResult(t, caller, "--resume", "fake-session", "continue")
			if resumed.Status != result.StatusSuccess || resumed.Metadata.CWD != cwd || resumed.Metadata.Model != "gpt-6-astra" || resumed.Metadata.Effort != "xhigh" || resumed.Metadata.ResumeWarning != "" {
				t.Fatalf("resume: %#v", resumed)
			}
			newJob, err := jobs.NewStore(cwd).Load(resumed.Metadata.JobID)
			if err != nil {
				t.Fatal(err)
			}
			// Git reports canonical paths: macOS temp folders sit behind a /private link and Windows ones can use 8.3 names.
			canonical, err := filepath.EvalSymlinks(cwd)
			if err != nil {
				t.Fatal(err)
			}
			expected := filepath.Join(jobs.NewStore(canonical).Root, newJob.ID)
			if filepath.Dir(newJob.LogPath) != expected {
				t.Fatalf("new job folder: %s, want %s", newJob.LogPath, expected)
			}
			old, err := jobs.NewStore(cwd).Load(job.ID)
			if err != nil || old.LogPath != job.LogPath {
				t.Fatalf("original folder changed: %#v %v", old, err)
			}
			matches, err := jobs.SessionJobs("codex", "fake-session", cwd)
			if err != nil || len(matches) != 2 {
				t.Fatalf("session jobs: %#v %v", matches, err)
			}
			// Local listing must find both locations without duplicate IDs.
			rows, err := app.NewService(app.Options{}).ListJobs(context.Background(), cwd, false)
			if err != nil || len(rows) != 2 {
				t.Fatalf("both locations: %#v %v", rows, err)
			}
			nested := filepath.Join(cwd, "nested")
			if err := os.Mkdir(nested, 0o755); err != nil {
				t.Fatal(err)
			}
			nestedJob := cliResult(t, caller, "--agent", "codex", "--model", "terra", "--cwd", nested, "nested task")
			status = cliResult(t, cwd, "--status", nestedJob.Metadata.JobID, "--cwd", cwd)
			if status.Metadata.CWD != nested {
				t.Fatalf("lookup changed target cwd: %#v", status)
			}
			for _, all := range []bool{false, true} {
				rows, err = app.NewService(app.Options{}).ListJobs(context.Background(), cwd, all)
				if err != nil || len(rows) != 3 {
					t.Fatalf("same checkout scanned twice: %#v %v", rows, err)
				}
			}

			otherRoot := filepath.Join(canonical, ".peeragent", "jobs")
			if legacy {
				otherRoot = jobs.NewStore(cwd).Root
			}
			if _, err := os.Stat(filepath.Join(otherRoot, job.ID)); !os.IsNotExist(err) {
				t.Fatalf("original job was duplicated: %v", err)
			}
		})
	}
}

func TestGitJobControlsAfterWorktreeRemoval(t *testing.T) {
	repo, _ := fakeCodexEnvironment(t)
	t.Setenv("PEERAGENT_FAKE_MODE", "friction-success")
	git := func(args ...string) {
		t.Helper()
		if data, err := exec.Command("git", append([]string{"-C", repo}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %s %v", args, data, err)
		}
	}
	git("init", "--quiet")
	git("-c", "user.name=Test", "-c", "user.email=test@example.invalid", "-c", "commit.gpgsign=false", "commit", "--allow-empty", "-qm", "fixture")
	linked := filepath.Join(t.TempDir(), "linked")
	git("worktree", "add", "--detach", linked)
	res := cliResult(t, repo, "--agent", "codex", "--model", "terra", "--cwd", linked, "task")
	id := res.Metadata.JobID
	git("worktree", "remove", linked)
	status := cliResult(t, repo, "--status", id)
	if status.Metadata.IndexedOnly || status.Status != result.StatusSuccess {
		t.Fatalf("status %#v", status)
	}
	for _, args := range [][]string{{"--jobs"}, {"--jobs", "--all"}, {"--jobs", "--cwd", linked}} {
		out, diag, err := controlOutput(t, repo, args...)
		if err != nil {
			t.Fatalf("%v: %v %s", args, err, diag)
		}
		rows := decodeJobLines(t, out)
		if len(rows) != 1 || rows[0].JobID != id || rows[0].Status != result.StatusSuccess {
			t.Fatalf("%v: %s", args, out)
		}
	}
	if _, err := jobs.NewStore(linked).ReadPrompt(id); err != nil {
		t.Fatal(err)
	}
}
