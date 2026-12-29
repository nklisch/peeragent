package main

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/nklisch/peeragent/internal/agypool"
	"github.com/nklisch/peeragent/internal/gemini"
	"github.com/nklisch/peeragent/internal/testsupport/fakeagy"
)

// TestRunPrimeJobTimeoutCancelsWorkerAndAgy verifies S1 end-to-end: when agy
// hangs during priming, RunPrimeJob's timeout cancels the detached worker and
// kills its agy via `peeragent --cancel JOB`, leaving no running job in the
// index to block later priming.
func TestRunPrimeJobTimeoutCancelsWorkerAndAgy(t *testing.T) {
	_, record, store := poolEnvironment(t, fakeagy.Script{
		SessionID:  "hung-sess",
		HoldPrompt: true,
		Updates:    []map[string]any{fakeagy.Text("starting hung turn")},
	}, "a")
	t.Setenv("PEERAGENT_TEST_HELPER_MAIN", "1")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	err = store.RunPrimeJob(ctx, exe, "a", gemini.QuotaGroupGemini)
	if err == nil || !strings.Contains(err.Error(), "timed out and was cancelled") {
		t.Fatalf("RunPrimeJob timeout err = %v, want timeout+cancelled", err)
	}

	// Verify the fake agy process actually started and was stopped by --cancel.
	var agyPID int
	for _, entry := range fakeagy.Read(t, record) {
		if entry.PID != 0 {
			agyPID = entry.PID
		}
	}
	if agyPID == 0 {
		t.Fatal("fake agy never started before timeout")
	}
	assertAgentGone(t, agyPID)

	// Verify no running job remains in the job index for account a.
	running, err := agypool.RunningJobs()
	if err != nil {
		t.Fatal(err)
	}
	if len(running["a"]) != 0 {
		t.Fatalf("lingering running jobs after timeout cancel: %+v", running["a"])
	}
}
