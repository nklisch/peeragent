package jobs

import (
	"os"
	"path/filepath"
	"testing"
)

func TestWorkerLockProvesLivenessAcrossNamespaces(t *testing.T) {
	cwd := t.TempDir()
	store := NewStore(cwd)
	job, err := store.Create(cwd, ExecSpec{Agent: "gemini", Access: "default"}, "task")
	if err != nil {
		t.Fatal(err)
	}
	lock, err := store.AcquireWorkerLock(job.ID)
	if err != nil {
		t.Fatalf("AcquireWorkerLock: %v", err)
	}
	defer lock.Close()

	// Record an unobservable PID (simulating a caller in another PID namespace
	// where kill(pid, 0) returns ESRCH).
	unseen := ProcessIdentity{PID: 99999999, BootID: bootID(), StartTime: "12345", PIDNS: "pid:[1]"}
	if err := store.RegisterWorkerWithLock(job.ID, job.Attempt, unseen); err != nil {
		t.Fatalf("RegisterWorkerWithLock: %v", err)
	}
	loaded, err := store.Load(job.ID)
	if err != nil {
		t.Fatal(err)
	}
	check, err := store.CheckWorker(loaded)
	if err != nil {
		t.Fatalf("CheckWorker(held): %v", err)
	}
	if check.Gone || check.Evidence != "worker_lock_held" || check.LockState != WorkerLockHeld {
		t.Fatalf("CheckWorker(held) = %+v, want Gone=false worker_lock_held", check)
	}

	// Releasing the kernel lock proves the worker exited.
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	check, err = store.CheckWorker(loaded)
	if err != nil {
		t.Fatalf("CheckWorker(free): %v", err)
	}
	if !check.Gone || check.Evidence != "worker_lock_free" || check.LockState != WorkerLockFree {
		t.Fatalf("CheckWorker(free) = %+v, want Gone=true worker_lock_free", check)
	}
}

func TestWorkerLockAbsentOnLockedJobStaysUnknown(t *testing.T) {
	cwd := t.TempDir()
	store := NewStore(cwd)
	job, err := store.Create(cwd, ExecSpec{Agent: "gemini", Access: "default"}, "task")
	if err != nil {
		t.Fatal(err)
	}
	unseen := ProcessIdentity{PID: 99999999, BootID: bootID(), StartTime: "12345"}
	if err := store.RegisterWorkerWithLock(job.ID, job.Attempt, unseen); err != nil {
		t.Fatal(err)
	}
	loaded, err := store.Load(job.ID)
	if err != nil {
		t.Fatal(err)
	}
	dir, err := store.jobDir(job.ID)
	if err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(filepath.Join(dir, workerLockName))
	check, err := store.CheckWorker(loaded)
	if err != nil {
		t.Fatalf("CheckWorker(absent): %v", err)
	}
	if check.Gone || check.Evidence != "worker_lock_absent" {
		t.Fatalf("CheckWorker(absent) = %+v, want Gone=false worker_lock_absent", check)
	}
}

func TestPIDNamespaceMismatchStaysUnknown(t *testing.T) {
	id := ProcessIdentity{
		PID:       99999999,
		BootID:    bootID(),
		StartTime: "12345",
		PIDNS:     "pid:[999999999999]",
	}
	check := id.Check()
	if check.Gone || check.Evidence != "pid_namespace_mismatch" {
		t.Fatalf("Check(pid_ns mismatch) = %+v, want Gone=false pid_namespace_mismatch", check)
	}
}
