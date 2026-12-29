package main

import (
	"strings"
	"testing"
	"time"

	"github.com/nklisch/peeragent/internal/jobs"
	"github.com/nklisch/peeragent/internal/result"
	"github.com/nklisch/peeragent/internal/testsupport/fakeagy"
)

func assertAgentGone(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for jobs.ProcessExists(pid) {
		if time.Now().After(deadline) {
			t.Fatalf("process %d still exists", pid)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func TestGeminiCancelReachesSessionCancel(t *testing.T) {
	// A command the agent started holds agy's output; it ends with the job.
	cwd, record := fakeAgyEnvironment(t, fakeagy.Script{HoldPrompt: true, Child: true, ChildHoldsOutput: true, Updates: []map[string]any{fakeagy.Text("Starting."), fakeagy.Tool("Run tests")}})
	launched := cliResult(t, cwd, "--async", "--agent", "gemini", "--model", "neon", "work")
	id := launched.Metadata.JobID
	store := jobs.NewStore(cwd)
	job, err := store.Load(id)
	if err != nil {
		t.Fatal(err)
	}
	// The session and the running tool reach --status while the turn runs.
	observed := waitForObservation(t, cwd, id, "--status", func(res result.Result) bool {
		progress, _ := jobs.ReadProgress(job.LogPath)
		// The progress file can advance after the status snapshot was read.
		return res.Metadata.AgentSession == "acp-session-1" && res.Metadata.LastMessage == "Starting." && progress.Event == "tool:Run tests"
	})
	if observed.Status != result.StatusRunning {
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
	for _, entry := range entries {
		if entry.ChildPID != 0 {
			assertAgentGone(t, entry.ChildPID)
		}
	}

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

// A resumed prompt agy refused never reached the agent: the replies it
// carried stay unread for the next one.
func TestGeminiRefusedResumeKeepsUnreadReplies(t *testing.T) {
	cwd, record := fakeAgyEnvironment(t, fakeagy.Script{HoldPrompt: true, Updates: []map[string]any{fakeagy.Text("Starting.")}})
	launched := cliResult(t, cwd, "--async", "--agent", "gemini", "--model", "neon", "work")
	id := launched.Metadata.JobID
	waitForObservation(t, cwd, id, "--status", func(res result.Result) bool { return res.Metadata.AgentSession == "acp-session-1" })
	cliResultTell(t, cwd, id, "a reply nobody has read")
	if cancelled := cliResult(t, cwd, "--cancel", id); cancelled.Status != result.StatusCancelled {
		t.Fatalf("cancel: %#v", cancelled)
	}

	fakeagy.Use(t, cwd, fakeagy.Script{PromptError: &fakeagy.RPCError{Code: -32602, Message: "Invalid params"}})
	refused := geminiJob(t, cwd, "--resume", "acp-session-1", "carry on")
	if refused.Status == result.StatusSuccess {
		t.Fatalf("refused prompt: %#v", refused)
	}
	fakeagy.Use(t, cwd, fakeagy.Script{Reply: "resumed"})
	resumed := geminiJob(t, cwd, "--resume", "acp-session-1", "carry on")
	if resumed.Status != result.StatusSuccess {
		t.Fatalf("resume: status=%s summary=%q", resumed.Status, resumed.Summary)
	}
	var prompt []byte
	for _, entry := range fakeagy.Read(t, record) {
		if entry.Method == "session/prompt" {
			prompt = entry.Params
		}
	}
	if !strings.Contains(string(prompt), "a reply nobody has read") {
		t.Fatalf("the reply was lost: %s", prompt)
	}
}
