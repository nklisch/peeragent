package app

import (
	"strings"
	"testing"
	"time"

	"github.com/nklisch/peeragent/internal/executil"
	"github.com/nklisch/peeragent/internal/input"
	"github.com/nklisch/peeragent/internal/result"
)

func TestUsageStopNamesItsReset(t *testing.T) {
	before := time.Now().UTC()
	got := ResultFromExecution(input.Delegation{Agent: "gemini", Model: "claude-opus-5-5"}, executil.Result{
		ExitCode:       3,
		UsageLimited:   true,
		UsageResetsIn:  131*time.Hour + 5*time.Minute + 8*time.Second,
		FailureMessage: "Individual quota reached. Resets in 131h5m8s.",
	}, nil)
	if got.Status != result.StatusUsageLimited || got.Metadata.UsageResetsAt == nil {
		t.Fatalf("got %#v", got)
	}
	want := before.Add(131 * time.Hour)
	if got.Metadata.UsageResetsAt.Before(want) || !strings.Contains(got.Summary, "resets at ") {
		t.Fatalf("reset %v summary %q", got.Metadata.UsageResetsAt, got.Summary)
	}
}

func TestClaudeModelStopMetadata(t *testing.T) {
	got := ResultFromExecution(input.Delegation{Agent: "claude", Model: "fable"}, executil.Result{
		UsageLimited: true, UsageScope: "pool", UsageGroup: "fable", FailureMessage: "Claude gateway: pool usage limit (fable)",
	}, nil)
	if got.Status != result.StatusUsageLimited || got.Metadata.UsageScope != "pool" || got.Metadata.UsageGroup != "fable" || !strings.Contains(got.Summary, "fable") {
		t.Fatal(got)
	}
}
