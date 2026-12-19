package main

import (
	"os"
	"path/filepath"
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

func TestManualResumeWritesManualClaimViaCLIForegroundAndAsync(t *testing.T) {
	for _, mode := range []string{"foreground", "async"} {
		t.Run(mode, func(t *testing.T) {
			cwd, _ := fakeCodexEnvironment(t)
			t.Setenv("HEAVYD_DASHBOARD", "http://127.0.0.1:1")
			t.Setenv("PEERAGENT_FAKE_MODE", "live")
			if err := os.WriteFile(filepath.Join(cwd, "fake-target-stop"), nil, 0o644); err != nil {
				t.Fatal(err)
			}
			store := jobs.NewStore(cwd)
			session := "parked-session-" + mode
			parked, err := store.Create(cwd, jobs.ExecSpec{Agent: "codex", Model: "gpt-6.3-astra", Effort: "high", Resume: session}, "initial")
			if err != nil {
				t.Fatal(err)
			}
			if err := store.WriteWaitSet(parked.ID, jobs.WaitSet{Mode: jobs.WaitAll, Members: []jobs.WaitMember{{Kind: app.RunnerHeavy, Handle: "123", Required: true}}}); err != nil {
				t.Fatal(err)
			}
			if err := app.FinishJob(store, parked, result.Result{Status: result.StatusSuccess, Metadata: result.Metadata{Agent: "codex", Model: "gpt-6.3-astra", Effort: "high", AgentSession: session}}); err != nil {
				t.Fatal(err)
			}
			if err := jobs.MarkSessionIndexed(session); err != nil {
				t.Fatal(err)
			}

			args := []string{"--agent", "codex", "--model", "astra", "--resume", session, "carry on"}
			if mode == "async" {
				args = append([]string{"--async"}, args...)
			}
			launched := cliResult(t, cwd, args...)
			if launched.Metadata.JobID == "" {
				t.Fatalf("missing job id: %+v", launched)
			}
			if mode == "async" {
				_ = cliResult(t, cwd, "--wait", launched.Metadata.JobID)
			}

			claim, err := store.ReadResumeClaim(parked.ID)
			if err != nil || claim == nil {
				t.Fatalf("claim missing after %s resume: %+v err=%v", mode, claim, err)
			}
			if claim.Job != launched.Metadata.JobID || !claim.Manual || claim.Failed != "" {
				t.Fatalf("claim = %+v, want Job=%s Manual=true", claim, launched.Metadata.JobID)
			}

			parkedOut := runCLIOutput(t, cwd, "list", "--parked", "--json")
			if strings.Contains(parkedOut, parked.ID) {
				t.Fatalf("turn %s still listed parked after %s resume: %s", parked.ID, mode, parkedOut)
			}
		})
	}
}
