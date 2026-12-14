package result

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/nklisch/peeragent/internal/executil"
)

func TestFormatJSON(t *testing.T) {
	encoded, err := FormatJSON(Result{Status: StatusSuccess, Summary: "done", Metadata: Metadata{JobID: "job-id"}})
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded["status"] != "success" {
		t.Fatalf("status = %v", decoded["status"])
	}
	if decoded["job_id"] != "job-id" || decoded["metadata"].(map[string]any)["job_id"] != "job-id" {
		t.Fatalf("job id aliases differ: %s", encoded)
	}
}

func TestFormatText(t *testing.T) {
	text := FormatText(Result{
		Status:       StatusFailed,
		Summary:      "failed",
		ChangedFiles: []string{"main.go"},
		Verification: []Verification{{Command: "go test ./...", Status: "failed"}},
		Details:      "stderr",
		Metadata: Metadata{
			CWD:          "/repo",
			Agent:        "codex",
			Access:       "default",
			Model:        "opus",
			AgentSession: "session-1",
			LogPath:      "/repo/.peeragent/runs/run.log",
			ExitCode:     1,
		},
	})
	for _, want := range []string{"Alt Subagent: failed", "Changed Files:", "Verification:", "Details:", "Metadata:", "agent: codex", "model: opus", "agent_session: session-1", "log_path: /repo/.peeragent/runs/run.log"} {
		if !strings.Contains(text, want) {
			t.Fatalf("text missing %q: %s", want, text)
		}
	}
}

func TestTextResultIncludesMessagePointer(t *testing.T) {
	text := FormatText(Result{Status: StatusFailed, Metadata: Metadata{JobID: "job-id", MessagePath: "/job/message.txt", FinalReceived: true}})
	for _, want := range []string{"message_path: /job/message.txt", "final_received: true"} {
		if !strings.Contains(text, want) {
			t.Fatalf("missing %q: %s", want, text)
		}
	}
}

func TestTextResultIncludesTokenUsageWhenPresent(t *testing.T) {
	text := FormatText(Result{
		Status: StatusSuccess,
		Metadata: Metadata{
			Agent: "claude",
			Usage: &executil.TokenUsage{
				InputTokens:              220,
				CacheCreationInputTokens: 450265,
				CacheReadInputTokens:     31484285,
				OutputTokens:             163941,
			},
		},
	})
	want := "- usage: input=220 cache_creation=450265 cache_read=31484285 output=163941"
	if !strings.Contains(text, want) {
		t.Fatalf("missing %q:\n%s", want, text)
	}
}

// A listing row keeps every note: a received final message adds to what
// could not be read, and a row with no job or start time prints "-" there.
func TestAJobListingRowKeepsEveryNote(t *testing.T) {
	text := FormatJobStatuses([]JobStatus{
		{JobID: "20260101T000000Z-00000000", Status: StatusRunning, Summary: "working", ReadError: "mailbox: permission denied", FinalReceived: true},
		{CWD: "/some/folder", Status: StatusUnreadable, ReadError: "list jobs: permission denied"},
	})
	for _, want := range []string{"working; could not read: mailbox: permission denied; final message received", "folder /some/folder; could not read: list jobs"} {
		if !strings.Contains(text, want) {
			t.Fatalf("missing %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "0001-01-01") {
		t.Fatalf("a zero start time printed:\n%s", text)
	}
	lines := strings.Split(strings.TrimSpace(text), "\n")
	if fields := strings.Fields(lines[2]); fields[0] != "-" || fields[1] != string(StatusUnreadable) {
		t.Fatalf("folder row: %q", lines[2])
	}
}
