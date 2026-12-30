package main

import (
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/nklisch/peeragent/internal/app"
	"github.com/nklisch/peeragent/internal/jobs"
	"github.com/nklisch/peeragent/internal/result"
)

// A launch that starts nothing says so first, fails, and prints no job id: a
// lead once took the busy session's job, named in the refusal, for his own and
// waited on it for 84 minutes. The session was named by its first job, which
// had ended long before; a later turn of it was the busy one.
func TestRefusedLaunchSaysSoFirstAndPrintsNoJobID(t *testing.T) {
	anyJobID := regexp.MustCompile(`[0-9]{8}T[0-9]{6}Z-[0-9a-f]{8}`)
	for _, last := range []string{"running", "parked", "finished"} {
		t.Run(last, func(t *testing.T) {
			fakeCodexEnvironment(t)
			t.Setenv("PEERAGENT_FAKE_MODE", "ordinary")
			cwd := t.TempDir()
			store := jobs.NewStore(cwd)
			turn := func(after time.Duration) jobs.Job {
				job := indexedTestJob(t, cwd)
				job.AgentSession, job.CreatedAt = "work-of-others", job.CreatedAt.Add(after)
				if err := store.Save(job); err != nil {
					t.Fatal(err)
				}
				return job
			}
			first, latest := turn(-time.Hour), turn(0)
			terminalTestJob(t, first, result.StatusSuccess)
			switch last {
			case "running":
				if err := store.WritePID(latest.ID, os.Getpid()); err != nil {
					t.Fatal(err)
				}
			case "parked":
				if err := store.WriteWaitSet(latest.ID, jobs.WaitSet{Mode: jobs.WaitAll, Members: []jobs.WaitMember{{Kind: app.RunnerHeavy, Handle: "7", Required: true}}}); err != nil {
					t.Fatal(err)
				}
				fallthrough
			case "finished":
				terminalTestJob(t, latest, result.StatusSuccess)
			}
			stdout, stderr, err := controlOutput(t, cwd, "--async", "--resume", first.ID, "--if-idle", "--cwd", cwd, "another task")
			got := decodeResult(t, []byte(stdout))
			if last == "finished" {
				if err != nil || got.JobID == "" {
					t.Fatalf("an idle session did not go on: %s %s %v", stdout, stderr, err)
				}
				cleanupAsyncJob(t, cwd, got.JobID)
				return
			}
			if err == nil || !strings.HasPrefix(stdout, `{"status":"refused"`) || anyJobID.MatchString(stdout+stderr) {
				t.Fatalf("refusal: %s %s %v", stdout, stderr, err)
			}
			if !strings.Contains(got.Summary, latest.ID[len(latest.ID)-8:]) || !strings.Contains(got.Summary, cwd) {
				t.Fatalf("it does not say which job has the session: %s", got.Summary)
			}
			if claim, err := store.ReadResumeClaim(latest.ID); err != nil || claim != nil {
				t.Fatalf("the refused launch claimed the other's turn: %#v %v", claim, err)
			}
		})
	}
}
