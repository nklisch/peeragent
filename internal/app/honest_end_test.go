package app

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nklisch/peeragent/internal/executil"
	"github.com/nklisch/peeragent/internal/jobs"
	"github.com/nklisch/peeragent/internal/result"
)

// Only a hand-back is "finished": a missing declared report or work that
// still runs is an end of its own, and no answer from heavy is told as that.
func TestATurnsEndSaysWhetherItHandedBack(t *testing.T) {
	const none = `{"queued":[],"running":[]}`
	const running = `{"queued":[],"running":[{"id":"build","state":"placing","owner":"session","command":"cargo build"}]}`
	for _, tc := range []struct {
		name            string
		returns, report string
		overview        string
		kind, reason    string
		unknown         bool
	}{
		{"no kind declared", "", "", none, jobs.TurnFinished, "", false},
		{"declared and handed back", "handoff", "done", none, jobs.TurnFinished, "", false},
		{"declared, not handed back", "handoff", "", none, jobs.TurnUnfinished, "no handoff report", false},
		{"its build still runs", "handoff", "done", running, jobs.TurnUnfinished, "1 job(s)", false},
		{"heavy does not answer", "handoff", "done", "", jobs.TurnFinished, "", true},
		{"unreadable report", "handoff", "damaged", none, jobs.TurnUnfinished, "could not be read", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fakeHeavy(t)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if tc.overview == "" {
					w.WriteHeader(http.StatusBadGateway)
					return
				}
				fmt.Fprint(w, tc.overview)
			}))
			defer server.Close()
			t.Setenv("HEAVYD_DASHBOARD", server.URL)
			cwd := t.TempDir()
			store := jobs.NewStore(cwd)
			job, err := store.Create(cwd, jobs.ExecSpec{Agent: "codex", Resume: "session", Returns: tc.returns}, "task")
			if err != nil {
				t.Fatal(err)
			}
			switch tc.report {
			case "":
			case "damaged":
				if err := os.WriteFile(filepath.Join(filepath.Dir(job.LogPath), "report.json"), []byte("{"), 0o600); err != nil {
					t.Fatal(err)
				}
			default:
				if err := store.WriteReport(job.ID, jobs.TurnReport{Kind: tc.returns, Text: tc.report, At: time.Now()}); err != nil {
					t.Fatal(err)
				}
			}
			if err := FinishJob(store, job, result.Result{Status: result.StatusSuccess, Metadata: result.Metadata{AgentSession: "session"}}); err != nil {
				t.Fatal(err)
			}
			if job, err = store.Load(job.ID); err != nil || job.Status != jobs.StatusComplete || job.TurnEnd == nil {
				t.Fatalf("job %#v %v", job, err)
			}
			end := job.TurnEnd
			if end.Kind != tc.kind || !strings.Contains(end.Reason, tc.reason) || (tc.reason == "") != (end.Reason == "") || end.LiveUnknown != tc.unknown {
				t.Fatalf("turn end %#v", end)
			}
			want := WaitExitFinished
			if tc.kind != jobs.TurnFinished {
				want = WaitExitStopped
			}
			if got := endCode(end, result.Result{Status: result.StatusSuccess}); got != want {
				t.Fatalf("wait exits %d, want %d", got, want)
			}
		})
	}
}

// Progress that cannot be written, as on a full disk, never ends a run.
func TestUnwritableProgressDoesNotEndTheRun(t *testing.T) {
	cwd := t.TempDir()
	store := jobs.NewStore(cwd)
	job, err := store.Create(cwd, testJobSpec(), "work")
	if err != nil {
		t.Fatal(err)
	}
	progress := filepath.Join(filepath.Dir(job.LogPath), "message.txt")
	if err := os.Mkdir(progress, 0o700); err != nil {
		t.Fatal(err)
	}
	recorder := NewProgressRecorder(store, job.ID)
	if err := recorder.Record(executil.Progress{AgentSession: "live", Message: "first"}); err != nil {
		t.Fatalf("ended the run: %v", err)
	}
	if err := os.Remove(progress); err != nil {
		t.Fatal(err)
	}
	if err := recorder.Record(executil.Progress{Event: "item.completed"}); err != nil {
		t.Fatal(err)
	}
	if job, err = store.Load(job.ID); err != nil || job.AgentSession != "live" || job.MessagePath == "" {
		t.Fatalf("the kept progress was lost: %#v %v", job, err)
	}
}
