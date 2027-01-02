package app

import (
	"testing"

	"github.com/nklisch/peeragent/internal/jobs"
)

func TestLegacyAssignmentSurvivesWorkerRewrite(t *testing.T) {
	t.Setenv("PEERAGENT_STATE_DIR", t.TempDir())
	cwd := t.TempDir()
	store := jobs.NewStore(cwd)
	create := func(prompt string) jobs.Job {
		t.Helper()
		j, err := store.Create(cwd, jobs.ExecSpec{Agent: "codex"}, prompt)
		if err != nil {
			t.Fatal(err)
		}
		if err := jobs.IndexJob(j.ID, cwd); err != nil {
			t.Fatal(err)
		}
		return j
	}
	old := create("Doors")
	source := create("Buildings")
	wake := create("Wait ended")
	for _, j := range []*jobs.Job{&source, &wake} {
		j.Origin = &jobs.JobRef{ID: old.ID, CWD: cwd}
		j.FollowerUnit = FollowerUnitName(source.ID)
		if err := store.Save(*j); err != nil {
			t.Fatal(err)
		}
	}
	// A follower can also start on an inline message. Its name alone proves nothing.
	if got := assignmentOf(wake); got.ID != old.ID {
		t.Fatalf("unconfirmed replacement: %+v", got)
	}
	for _, stale := range []jobs.Job{source, wake} {
		if err := RepairAssignment(source.ID, old.ID, stale.ID); err != nil {
			t.Fatal(err)
		}
		repaired, err := store.Load(stale.ID)
		if err != nil || repaired.Origin == nil || repaired.Origin.ID != source.ID {
			t.Fatalf("saved origin: %v %v", repaired.Origin, err)
		}
		if err := store.Save(stale); err != nil {
			t.Fatal(err)
		}
		restarted, err := store.Load(stale.ID)
		if err != nil {
			t.Fatal(err)
		}
		if start, task := readAssignment(restarted); start.ID != source.ID || task != "Buildings" {
			t.Fatalf("restart got %s from %s", task, start.ID)
		}
	}
	wake.Origin = &jobs.JobRef{ID: wake.ID, CWD: cwd}
	if got := assignmentOf(wake); got.ID != wake.ID {
		t.Fatalf("overrode later assignment: %+v", got)
	}
}
