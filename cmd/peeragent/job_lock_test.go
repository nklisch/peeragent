package main

import (
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/nklisch/peeragent/internal/jobs"
	"github.com/nklisch/peeragent/internal/result"
)

// fakeCodexUnderLockContention reports its final message, waits until the test
// holds the job's lock, then completes its turn and exits: the worker records
// that last event, and then the result, while another process holds the lock.
func fakeCodexUnderLockContention() {
	fmt.Println(`{"type":"item.completed","item":{"type":"agent_message","text":"the final report"}}`)
	for {
		if _, err := os.Stat(os.Getenv("PEERAGENT_FAKE_GATE")); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	fmt.Println(`{"type":"task_complete","last_agent_message":"the final report"}`)
}

// A live job whose lock another process holds past the bounded lock wait, while
// it records an event and again while it records its result, still finishes and
// records its real result: contention never ends the job or records it failed.
func TestAJobFinishesWhileAnotherProcessHoldsItsLock(t *testing.T) {
	cwd, _ := fakeCodexEnvironment(t)
	t.Setenv("PEERAGENT_FAKE_MODE", "lock-contention")
	launched := cliResult(t, cwd, "--async", "--json", "--agent", "codex", "--model", "astra", "--full-access", "finish the task")
	id, dir := launched.Metadata.JobID, launched.Metadata.CWD
	store := jobs.NewStore(dir)
	for deadline := time.Now().Add(30 * time.Second); ; {
		if job, err := store.Load(id); err == nil && job.MessagePath != "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the job never recorded its message")
		}
		time.Sleep(20 * time.Millisecond)
	}
	// Two bounded waits and a margin: the event the job records once the gate
	// opens, then its result.
	hold := 12 * time.Second
	held := make(chan struct{})
	released := make(chan error, 1)
	go func() {
		released <- store.WithJobLock(id, func() error {
			close(held)
			time.Sleep(hold)
			return nil
		})
	}()
	select {
	case <-held:
	case err := <-released:
		t.Fatalf("take the job's lock: %v", err)
	}
	if err := os.WriteFile(os.Getenv("PEERAGENT_FAKE_GATE"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	got, code := controlExit(t, cwd, "--wait", id, "--cwd", dir)
	if err := <-released; err != nil {
		t.Fatalf("hold the job's lock: %v", err)
	}
	if code != 0 || got.Status != result.StatusSuccess || finalMessage(got) != "the final report" || got.FailureReason != "" {
		t.Fatalf("wait: status=%s final=%q failure=%q exit=%d summary=%q", got.Status, finalMessage(got), got.FailureReason, code, got.Summary)
	}
	if job, err := store.Load(id); err != nil || job.Status != jobs.StatusComplete {
		t.Fatalf("job record: %#v, %v", job, err)
	}
}
