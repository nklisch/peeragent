package app

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/nklisch/peeragent/internal/jobs"
	"github.com/nklisch/peeragent/internal/result"
)

func TestReconcileRecordsSealAuditAndFinishJobRecoversWrongSeal(t *testing.T) {
	cwd := t.TempDir()
	store := jobs.NewStore(cwd)
	job, err := store.Create(cwd, testJobSpec(), "do work")
	if err != nil {
		t.Fatal(err)
	}
	lock, err := store.AcquireWorkerLock(job.ID)
	if err != nil {
		t.Fatal(err)
	}
	unseen := jobs.ProcessIdentity{PID: 99999999, BootID: jobs.SelfIdentity().BootID, StartTime: "12345"}
	if err := store.RegisterWorkerWithLock(job.ID, job.Attempt, unseen); err != nil {
		t.Fatal(err)
	}
	loaded, err := store.Load(job.ID)
	if err != nil {
		t.Fatal(err)
	}

	// While worker.lock is held, reconcileWorker refuses to seal even when PID is unseen.
	kept, err := reconcileWorker(store, loaded)
	if err != nil {
		t.Fatal(err)
	}
	if kept.Status != jobs.StatusRunning {
		t.Fatalf("reconcileWorker sealed live locked worker: status=%q", kept.Status)
	}

	// Release lock so reconcileWorker seals with full audit record.
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	sealed, err := reconcileWorker(store, loaded)
	if err != nil {
		t.Fatal(err)
	}
	if sealed.Status != jobs.StatusInterrupted {
		t.Fatalf("status = %q, want interrupted", sealed.Status)
	}
	if sealed.Seal == nil || sealed.Seal.By.PID != os.Getpid() || sealed.Seal.Check.Evidence != "worker_lock_free" {
		t.Fatalf("job.Seal = %+v, want caller pid and worker_lock_free", sealed.Seal)
	}
	stored, exists, err := readStoredResult(sealed.ResultPath)
	if err != nil || !exists {
		t.Fatalf("readStoredResult: exists=%v err=%v", exists, err)
	}
	if stored.Metadata.Seal == nil || stored.Metadata.Seal.Check.Evidence != "worker_lock_free" {
		t.Fatalf("result.Metadata.Seal = %+v, want worker_lock_free", stored.Metadata.Seal)
	}
	if !strings.Contains(stored.Metadata.StopMessage, "worker_lock_free") {
		t.Fatalf("StopMessage = %q, want evidence named", stored.Metadata.StopMessage)
	}

	// If the real worker finishes after a wrong worker_interrupted seal, its
	// real result replaces the wrong seal instead of being discarded.
	if err := FinishJob(store, sealed, result.Result{
		Status:       result.StatusSuccess,
		Summary:      "real worker finished",
		ChangedFiles: []string{"a.go"},
		Verification: []result.Verification{},
		Metadata:     result.Metadata{CWD: cwd, JobID: job.ID},
	}); err != nil {
		t.Fatalf("FinishJob after wrong seal: %v", err)
	}
	recovered, err := store.Load(job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if recovered.Status != jobs.StatusComplete {
		t.Fatalf("recovered status = %q, want complete", recovered.Status)
	}
	raw, err := os.ReadFile(recovered.ResultPath)
	if err != nil {
		t.Fatal(err)
	}
	var got result.Result
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if got.Status != result.StatusSuccess || got.Summary != "real worker finished" {
		t.Fatalf("recovered result = %+v, want success/real worker finished", got)
	}
	if !strings.Contains(got.Metadata.RecordWarning, "worker_interrupted") {
		t.Fatalf("RecordWarning = %q, want note of prior wrong seal", got.Metadata.RecordWarning)
	}
	if got.Metadata.Seal == nil || got.Metadata.Seal.Check.Evidence != "worker_lock_free" {
		t.Fatalf("preserved Seal = %+v, want original seal audit", got.Metadata.Seal)
	}
}
