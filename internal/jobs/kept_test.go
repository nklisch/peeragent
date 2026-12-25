package jobs

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Age alone removes no parked turn that somebody may still resume.
func TestAnOldParkedRecordIsKept(t *testing.T) {
	t.Setenv("PEERAGENT_STATE_DIR", t.TempDir())
	root := t.TempDir()
	store := Store{Root: filepath.Join(root, sha256Hex("folder"), ".peeragent", "jobs")}
	later := time.Now().Add(resultRetention + time.Hour)
	for id, parked := range map[string]string{"20260101T000000Z-00000001": "waiting", "20260101T000000Z-00000002": "resumed", "20260101T000000Z-00000003": ""} {
		dir := filepath.Join(store.Root, id)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		job := Job{ID: id, Status: StatusComplete, UpdatedAt: time.Now(), LogPath: filepath.Join(dir, "agent.log"), TurnEnd: &TurnEnd{Kind: TurnFinished}}
		if parked != "" {
			job.TurnEnd.Kind = TurnSuspended
		}
		if err := store.Save(job); err != nil {
			t.Fatal(err)
		}
		if parked == "resumed" {
			if err := store.ClaimResume(id, ResumeClaim{Turn: id, Job: "20260101T000000Z-00000009"}); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := pruneRecords(root, later); err != nil {
		t.Fatal(err)
	}
	ids, err := store.ListIDs()
	if err != nil || len(ids) != 1 || ids[0] != "20260101T000000Z-00000001" {
		t.Fatalf("kept %v %v", ids, err)
	}
}

// A dead worker's reserved message comes back although its number lives on.
func TestAReusedProcessNumberHoldsNoMessage(t *testing.T) {
	attempt := InboxAttempt{ID: "a", ProcessIdentity: SelfIdentity(), Path: filepath.Join(t.TempDir(), "a.json")}
	if attempt.StartTime == "" {
		t.Skip("this system names no process start")
	}
	if got, err := inboxAttemptOutcome(attempt); err != nil || got != InboxAttemptRunning {
		t.Fatalf("own attempt %s %v", got, err)
	}
	attempt.StartTime = "1"
	if got, err := inboxAttemptOutcome(attempt); err != nil || got != InboxAttemptReleased {
		t.Fatalf("another process's attempt %s %v", got, err)
	}
}
