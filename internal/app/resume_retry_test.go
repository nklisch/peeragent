package app

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nklisch/peeragent/internal/jobs"
	"github.com/nklisch/peeragent/internal/result"
)

// unbegunLauncher fails its first resumes before their turn began (or after
// it did, with began), then hands back a report.
type unbegunLauncher struct {
	finishingLauncher
	fails int
	began bool
}

func (l *unbegunLauncher) Launch(executable string, job jobs.Job) error {
	l.mu.Lock()
	failing := len(l.started) < l.fails
	if failing {
		l.started = append(l.started, job)
	}
	l.mu.Unlock()
	if !failing {
		return l.finishingLauncher.Launch(executable, job)
	}
	res := result.Result{Status: result.StatusFailed, Summary: "no answer", FailureReason: "no answer",
		Metadata: result.Metadata{AgentSession: job.Session(), ExitCode: 1, BeforeWork: !l.began}}
	AdviseUnbegunTurn(job, &res)
	return FinishJob(jobs.NewStore(job.CWD), job, res)
}

func TestAResumeThatNeverBeganIsTriedAgain(t *testing.T) {
	for _, tc := range []struct {
		name   string
		fails  int
		began  bool
		starts int
		code   int
	}{
		{"until it works", 2, false, 3, WaitExitFinished},
		{"a few times only", 100, false, 4, WaitExitStopped},
		{"never once work began", 100, true, 1, WaitExitStopped},
	} {
		t.Run(tc.name, func(t *testing.T) {
			heavyDir := fakeHeavy(t)
			pauses := resumeRetryPauses
			resumeRetryPauses = []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond}
			followInterval, claimerPollEvery = 20*time.Millisecond, 20*time.Millisecond
			t.Cleanup(func() {
				resumeRetryPauses, followInterval, claimerPollEvery = pauses, 2*time.Second, time.Second
			})
			launcher := &unbegunLauncher{fails: tc.fails, began: tc.began}
			service := NewService(Options{Launcher: launcher, Executable: func() (string, error) { return "fake", nil }})
			cwd := t.TempDir()
			parked := suspendedTurn(t, service, cwd)
			if err := os.WriteFile(filepath.Join(heavyDir, "ended-123"), nil, 0o644); err != nil {
				t.Fatal(err)
			}
			follow := func() {
				res, code, err := service.Follow(t.Context(), WaitRequest{JobID: parked.ID, CWD: cwd})
				if err != nil || code != tc.code {
					t.Errorf("follow: %v exit %d, want %d (%s)", err, code, tc.code, res.Summary)
				}
				if tc.code == WaitExitStopped && strings.Contains(res.Summary, "--resume "+res.Metadata.JobID) == tc.began {
					t.Errorf("summary %q", res.Summary)
				}
			}
			var wg sync.WaitGroup
			for range 2 {
				wg.Add(1)
				go func() { defer wg.Done(); follow() }()
			}
			wg.Wait()
			follow() // a later follower reads the same end and starts nothing
			if launcher.count() != tc.starts {
				t.Fatalf("%d resumes started, want %d", launcher.count(), tc.starts)
			}
			store := jobs.NewStore(cwd)
			first, _ := store.ReadPrompt(launcher.started[0].ID)
			last, _ := store.ReadPrompt(launcher.started[tc.starts-1].ID)
			if first == "" || first != last || launcher.started[tc.starts-1].Session() != parked.Session() {
				t.Fatalf("last try sent %q to %s, first %q", last, launcher.started[tc.starts-1].Session(), first)
			}
		})
	}
}
