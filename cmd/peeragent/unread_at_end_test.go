package main

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/nklisch/peeragent/internal/app"
	"github.com/nklisch/peeragent/internal/jobs"
	"github.com/nklisch/peeragent/internal/result"
)

// finishedJobWithMessages makes a finished job with a recorded session and two
// messages from its launcher, read by the job or not.
func finishedJobWithMessages(t *testing.T, read bool) (string, jobs.Job) {
	t.Helper()
	// One fake environment a test: its state folder holds the records of every job the test makes.
	if os.Getenv("PEERAGENT_FAKE_RECORD") == "" {
		fakeCodexEnvironment(t)
	}
	cwd := t.TempDir()
	job := indexedTestJob(t, cwd)
	job.AgentSession = "session-unread"
	store := jobs.NewStore(cwd)
	if err := store.Save(job); err != nil {
		t.Fatal(err)
	}
	service := app.NewService(app.Options{})
	for _, text := range []string{"use the designer's layout", "keep the old name"} {
		if err := service.Tell(context.Background(), app.JobRequest{CWD: cwd, JobID: job.ID}, "launcher", text); err != nil {
			t.Fatal(err)
		}
	}
	if read {
		if err := store.ReadInboxContext(context.Background(), job.ID, func([]jobs.Message) error { return nil }); err != nil {
			t.Fatal(err)
		}
	}
	terminalTestJob(t, job, result.StatusSuccess)
	return cwd, job
}

func exitCode(t *testing.T, err error) int {
	t.Helper()
	if err == nil {
		return 0
	}
	exit, ok := err.(*exec.ExitError)
	if !ok {
		t.Fatalf("run: %v", err)
	}
	return exit.ExitCode()
}

func TestWaitFlagsAJobThatEndedWithUnreadMessages(t *testing.T) {
	cwd, job := finishedJobWithMessages(t, false)
	stdout, stderr, err := controlOutput(t, cwd, "--wait", job.ID)
	if code := exitCode(t, err); code != result.ExitUnread {
		t.Fatalf("wait exit %d, want %d: %s %s", code, result.ExitUnread, stdout, stderr)
	}
	got := decodeResult(t, []byte(stdout))
	first, rest, _ := strings.Cut(got.Summary, "\n")
	if !strings.HasPrefix(first, "UNREAD: 2 messages to this job were never read (oldest ") ||
		!strings.Contains(first, "peeragent --resume-unread "+job.ID) || !strings.Contains(first, "session-unread") || rest != "finished" {
		t.Fatalf("summary %q", got.Summary)
	}
	if got.InboxUnread != 2 || got.OldestUnreadAge == "" {
		t.Fatalf("top-level unread fields %#v", got)
	}
	var raw map[string]any
	if err := json.Unmarshal([]byte(stdout), &raw); err != nil || raw["inbox_unread"] != float64(2) || raw["oldest_unread_age"] == nil {
		t.Fatalf("JSON top level %v %v", raw, err)
	}

	text, _, err := controlOutput(t, cwd, "--text", "--wait", job.ID)
	if code := exitCode(t, err); code != result.ExitUnread {
		t.Fatalf("text wait exit %d", code)
	}
	if !strings.Contains(text, "Summary:\nUNREAD: 2 messages") {
		t.Fatalf("text summary %s", text)
	}
	// --wait-any keeps --wait's exits.
	if _, _, err := controlOutput(t, cwd, "--wait-any", job.ID); exitCode(t, err) != result.ExitUnread {
		t.Fatalf("wait-any exit %v", err)
	}
	// --result reports without failing the command.
	if res := cliResult(t, cwd, "--result", job.ID); !strings.HasPrefix(res.Summary, "UNREAD: 2 messages") {
		t.Fatalf("result summary %q", res.Summary)
	}
}

func TestWaitIsCleanWhenEveryMessageWasRead(t *testing.T) {
	cwd, job := finishedJobWithMessages(t, true)
	stdout, stderr, err := controlOutput(t, cwd, "--wait", job.ID)
	if code := exitCode(t, err); code != 0 {
		t.Fatalf("wait exit %d: %s %s", code, stdout, stderr)
	}
	got := decodeResult(t, []byte(stdout))
	if got.Summary != "finished" || got.InboxUnread != 0 || got.OldestUnreadAge != "" {
		t.Fatalf("clean result %#v", got)
	}
}

func TestResumeUnreadResumesTheJobsSession(t *testing.T) {
	cwd, job := finishedJobWithMessages(t, false)
	args, err := resumeUnreadArgs(context.Background(), []string{job.ID, "--effort", "medium"})
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(args, " ")
	if !strings.HasPrefix(joined, "--resume session-unread --agent codex --cwd "+cwd+" --async --effort medium -- ") {
		t.Fatalf("resume args %q", joined)
	}
	readCwd, readJob := finishedJobWithMessages(t, true)
	if _, err := resumeUnreadArgs(context.Background(), []string{readJob.ID, "--cwd", readCwd}); err == nil || !strings.Contains(err.Error(), "no unread messages") {
		t.Fatalf("read job resumed: %v", err)
	}

	// End-to-end: --resume-unread delivers the unread messages and marks them read.
	t.Setenv("PEERAGENT_FAKE_MODE", "messaging")
	if err := jobs.IndexSession("codex", "session-unread", cwd); err != nil {
		t.Fatal(err)
	}
	launched := cliResult(t, cwd, "--resume-unread", job.ID)
	final := cliResult(t, cwd, "--wait", launched.Metadata.JobID)
	if !strings.Contains(final.Details, "use the designer's layout") || !strings.Contains(final.Details, "keep the old name") {
		t.Fatalf("resume-unread missing messages: %s", final.Details)
	}
	if m, err := jobs.NewStore(cwd).Mailbox(job.ID); err != nil || m.UnreadCount() != 0 {
		t.Fatalf("resume-unread did not mark read: %#v %v", m, err)
	}
}
