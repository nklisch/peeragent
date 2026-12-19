package main

import (
	"strings"
	"testing"

	"github.com/nklisch/peeragent/internal/app"
	"github.com/nklisch/peeragent/internal/jobs"
	"github.com/nklisch/peeragent/internal/result"
)

func TestParkedListingNamesFailedResume(t *testing.T) {
	cwd, _ := fakeCodexEnvironment(t)
	t.Setenv("HEAVYD_DASHBOARD", "http://127.0.0.1:1")
	store := jobs.NewStore(cwd)
	job, err := store.Create(cwd, jobs.ExecSpec{Agent: "codex", Resume: "session"}, "work")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.WriteWaitSet(job.ID, jobs.WaitSet{Mode: jobs.WaitAll, Members: []jobs.WaitMember{{Kind: app.RunnerHeavy, Handle: "123", Required: true}}}); err != nil {
		t.Fatal(err)
	}
	if err := app.FinishJob(store, job, result.Result{Status: result.StatusSuccess}); err != nil {
		t.Fatal(err)
	}
	claim := jobs.ResumeClaim{Turn: job.ID, Job: "resume", CWD: cwd, Failed: "permission denied"}
	if err := store.WithJobLock(job.ID, func() error { return store.ClaimResume(job.ID, claim) }); err != nil {
		t.Fatal(err)
	}
	for _, format := range []string{"--text", "--json"} {
		out := runCLIOutput(t, cwd, "list", "--parked", format)
		if !strings.Contains(out, job.ID) || !strings.Contains(out, "failed") || !strings.Contains(out, claim.Failed) {
			t.Fatalf("%s missing failed resume: %s", format, out)
		}
	}
}
