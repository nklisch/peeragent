package app

import (
	"syscall"
	"testing"

	"github.com/nklisch/peeragent/internal/jobs"
)

func TestResumeWorkerRetriesItsOwnReservation(t *testing.T) {
	cwd := t.TempDir()
	store := jobs.NewStore(cwd)
	job, err := store.Create(cwd, jobs.ExecSpec{Agent: "codex", Resume: "session"}, "resume")
	if err != nil {
		t.Fatal(err)
	}
	job.ResumeOf = &jobs.JobRef{ID: "parked", CWD: cwd}
	if err := store.Save(job); err != nil {
		t.Fatal(err)
	}
	attempts := 0
	err = startResumeWorker(job.ID, cwd, job.Attempt, func(reserved jobs.Job) error {
		attempts++
		if attempts == 1 {
			return syscall.EAGAIN
		}
		return store.RegisterWorker(job.ID, reserved.Attempt, jobs.SelfIdentity())
	})
	if err != nil {
		t.Fatal(err)
	}
	current, err := store.Load(job.ID)
	if err != nil || attempts != 2 || current.Worker == nil {
		t.Fatalf("after %d spawns, worker = %+v, err = %v", attempts, current.Worker, err)
	}
}
