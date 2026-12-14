package result

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/nklisch/peeragent/internal/executil"
)

func TestResultJSONFields(t *testing.T) {
	res := Result{
		Status:       StatusSuccess,
		Summary:      "done",
		ChangedFiles: []string{"main.go"},
		Verification: []Verification{{Command: "go test ./...", Status: "passed"}},
		Metadata: Metadata{
			CWD:          "/repo",
			Agent:        "codex",
			Access:       "default",
			Profile:      "peeragent",
			Effort:       "medium",
			AgentSession: "session-1",
			ExitCode:     0,
			LogPath:      "/repo/.peeragent/runs/run.log",
		},
	}

	encoded, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}
	got := string(encoded)
	for _, want := range []string{
		`"status"`,
		`"summary"`,
		`"changed_files"`,
		`"verification"`,
		`"metadata"`,
		`"agent"`,
		`"exit_code"`,
		`"effort"`,
		`"agent_session"`,
		`"log_path"`,
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("encoded result missing %s: %s", want, got)
		}
	}
	if strings.Contains(got, `"usage"`) {
		t.Fatalf("encoded result unexpectedly included usage when nil: %s", got)
	}
}

func TestResultJSONIncludesTokenUsageWhenPresent(t *testing.T) {
	res := Result{
		Status:       StatusSuccess,
		Summary:      "OK",
		ChangedFiles: []string{},
		Verification: []Verification{},
		Metadata: Metadata{
			Agent:        "claude",
			Model:        "fable",
			AgentLogPath: "/repo/.peeragent/jobs/job-1/claude-1.log",
			Usage: &executil.TokenUsage{
				InputTokens:              220,
				CacheCreationInputTokens: 450265,
				CacheReadInputTokens:     31484285,
				OutputTokens:             163941,
			},
		},
	}

	encoded, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}
	var decoded Result
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.Metadata.Usage == nil || *decoded.Metadata.Usage != *res.Metadata.Usage {
		t.Fatalf("decoded usage = %#v, want %#v", decoded.Metadata.Usage, res.Metadata.Usage)
	}
	if decoded.Metadata.AgentLogPath != res.Metadata.AgentLogPath {
		t.Fatalf("decoded agent_log_path = %q, want %q", decoded.Metadata.AgentLogPath, res.Metadata.AgentLogPath)
	}
}
