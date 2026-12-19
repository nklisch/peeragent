package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nklisch/peeragent/internal/executil"
	"github.com/nklisch/peeragent/internal/input"
	"github.com/nklisch/peeragent/internal/jobs"
	"github.com/nklisch/peeragent/internal/result"
)

// fakeHeavy reports queued jobs on a short check unless DIR/ended-N
// exists. A follower sees the first job finish, or all of them with --all.
func fakeHeavy(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	script := `#!/bin/sh
dir="` + dir + `"
[ "$1" = wait ] || exit 2
shift
slice=0; handles=""; all=0
while [ $# -gt 0 ]; do
  case "$1" in
    --all) all=1 ;;
    --json) ;;
    --longest) slice=$2; shift ;;
    *) handles="$handles $1" ;;
  esac
  shift
done
if [ -f "$dir/unreachable" ]; then
  rm "$dir/unreachable"
  echo "heavy unavailable" >&2
  exit 1
fi
if [ -f "$dir/cancelled" ]; then
  echo '{"exit":0,"handles":[{"handle":"123","job":123,"state":"cancelled","verdict":"ended","exit":143}]}'
  exit 0
fi
sep=""; out='{"handles": ['; code=0
for h in $handles; do
  case "$h" in *[!0-9]*) echo "heavy: $h is not a heavy job" >&2; exit 2 ;; esac
  if [ -e "$dir/ended-$h" ] || { [ "$slice" != 1s ] && { [ "$all" = 1 ] || [ -z "$sep" ]; }; }; then
    state=succeeded
  else
    state=queued
    if [ "$slice" = 1s ]; then code=82; fi
  fi
  out="$out$sep{\"handle\": \"$h\", \"job\": $h, \"job_id\": \"id$h\", \"state\": \"$state\"}"; sep=", "
done
echo "$out]}"; exit $code
`
	if err := os.WriteFile(filepath.Join(dir, "heavy"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	// The end-of-turn listing of live heavy jobs reads nothing in a test.
	t.Setenv("HEAVYD_DASHBOARD", "http://127.0.0.1:1/api/overview")
	return dir
}

// finishingLauncher stands in for a worker whose turn hands back a report at
// once, and counts the turns it started.
type finishingLauncher struct {
	mu      sync.Mutex
	started []jobs.Job
}

func (f *finishingLauncher) Launch(_ string, job jobs.Job) error {
	f.mu.Lock()
	f.started = append(f.started, job)
	f.mu.Unlock()
	store := jobs.NewStore(job.CWD)
	if err := store.WriteReport(job.ID, jobs.TurnReport{Kind: "handoff", Text: "Item: x\nall done", At: time.Now()}); err != nil {
		return err
	}
	return FinishJob(store, job, result.Result{Status: result.StatusSuccess, Summary: "done", Metadata: result.Metadata{AgentSession: job.Session()}})
}

func (f *finishingLauncher) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.started)
}

// suspendedTurn launches a job in cwd, gives it a session, parks it on heavy
// job 123 and ends its turn.
func suspendedTurn(t *testing.T, _ *Service, cwd string) jobs.Job {
	t.Helper()
	service := NewService(Options{Launcher: &fakeLauncher{}, Executable: func() (string, error) { return "fake", nil }})
	launched, err := service.Launch(context.Background(), normalizedDelegation(t, input.Delegation{Agent: "codex", Model: "astra", Effort: "high", CWD: cwd, TaskText: "build the thing", Returns: "handoff"}))
	if err != nil {
		t.Fatal(err)
	}
	store := jobs.NewStore(cwd)
	id := launched.Metadata.JobID
	if err := RecordJobProgress(store, id, executil.Progress{Event: "thread.started", AgentSession: "sess-" + id}); err != nil {
		t.Fatal(err)
	}
	receipt, err := service.Park(context.Background(), ParkRequest{Store: store, JobID: id, Handles: []string{"#123"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(receipt.Members) != 1 || receipt.Members[0].Handle != "123" || receipt.Members[0].Ended || receipt.Mode != jobs.WaitAll {
		t.Fatalf("park receipt %#v", receipt)
	}
	job, err := store.Load(id)
	if err != nil {
		t.Fatal(err)
	}
	if err := FinishJob(store, job, result.Result{Status: result.StatusSuccess, Summary: "parked", Metadata: result.Metadata{AgentSession: job.Session()}}); err != nil {
		t.Fatal(err)
	}
	job, err = store.Load(id)
	if err != nil {
		t.Fatal(err)
	}
	if job.TurnEnd == nil || job.TurnEnd.Kind != jobs.TurnSuspended {
		t.Fatalf("turn end %#v", job.TurnEnd)
	}
	return job
}

func TestASuspendedTurnIsResumedOnceByAnyNumberOfFollowers(t *testing.T) {
	heavyDir := fakeHeavy(t)
	followInterval, claimerPollEvery = 20*time.Millisecond, 20*time.Millisecond
	t.Cleanup(func() { followInterval, claimerPollEvery = 2*time.Second, time.Second })
	launcher := &finishingLauncher{}
	service := NewService(Options{Launcher: launcher, Executable: func() (string, error) { return "fake", nil }})
	cwd := t.TempDir()
	parked := suspendedTurn(t, service, cwd)

	open, err := service.OpenContinuations(context.Background())
	if err != nil || len(open) != 1 || open[0].Metadata.JobID != parked.ID {
		t.Fatalf("open continuations %#v %v", open, err)
	}
	if err := os.WriteFile(filepath.Join(heavyDir, "ended-123"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	results := make([]result.Result, 3)
	codes := make([]int, 3)
	for i := range results {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			res, code, err := service.Follow(context.Background(), WaitRequest{JobID: parked.ID, CWD: cwd})
			if err != nil {
				t.Errorf("follower %d: %v", i, err)
			}
			results[i], codes[i] = res, code
		}(i)
	}
	wg.Wait()
	if launcher.count() != 1 {
		t.Fatalf("%d resumes started, want exactly one", launcher.count())
	}
	resumed := launcher.started[0]
	if resumed.Session() != parked.Session() || resumed.ResumeOf == nil || resumed.ResumeOf.ID != parked.ID || resumed.Spec.Returns != "handoff" {
		t.Fatalf("resume job %#v", resumed)
	}
	prompt, _ := jobs.NewStore(cwd).ReadPrompt(resumed.ID)
	if !strings.Contains(prompt, "job #123 ended") || !strings.Contains(prompt, "peeragent inbox") {
		t.Fatalf("resume prompt %q", prompt)
	}
	for i, res := range results {
		if codes[i] != WaitExitFinished || res.Metadata.JobID != resumed.ID || res.TurnEnd == nil || res.TurnEnd.Kind != jobs.TurnFinished || res.TurnEnd.Report == nil || res.TurnEnd.Report.Kind != "handoff" {
			t.Fatalf("follower %d hand-off %#v (exit %d)", i, res.TurnEnd, codes[i])
		}
	}
	open, err = service.OpenContinuations(context.Background())
	if err != nil || len(open) != 0 {
		t.Fatalf("still open after the resume: %#v %v", open, err)
	}
	lineage, err := service.SessionJobs(context.Background(), parked.Session())
	if err != nil || len(lineage) != 2 || lineage[0].JobID != parked.ID || lineage[0].TurnEnd != jobs.TurnSuspended || lineage[0].ResumedBy != resumed.ID || lineage[1].TurnEnd != jobs.TurnFinished {
		t.Fatalf("session lineage %#v %v", lineage, err)
	}
}

func TestFollowerRetriesAfterHeavyOutageAndResumesOnCancellation(t *testing.T) {
	dir := fakeHeavy(t)
	launcher := &finishingLauncher{}
	service := NewService(Options{Launcher: launcher, Executable: func() (string, error) { return "fake", nil }})
	cwd := t.TempDir()
	parked := suspendedTurn(t, service, cwd)
	if parked.TurnEnd.WaitSet.Members[0].State != "queued" {
		t.Fatal("expected queued member")
	}
	for _, marker := range []string{"unreachable", "cancelled"} {
		if err := os.WriteFile(filepath.Join(dir, marker), nil, 0644); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	res, code, err := service.Follow(ctx, WaitRequest{JobID: parked.ID, CWD: cwd})
	if err != nil || code != WaitExitFinished || launcher.count() != 1 {
		t.Fatalf("follow: %v exit %d, %d resumes", err, code, launcher.count())
	}
	prompt, err := jobs.NewStore(cwd).ReadPrompt(res.Metadata.JobID)
	if err != nil || !strings.Contains(prompt, "cancelled") || !strings.Contains(prompt, "exit 143") {
		t.Fatalf("resume prompt %q: %v", prompt, err)
	}
}

func TestAWaitSetWakesOnEveryRequiredMemberOrOnTheFirst(t *testing.T) {
	for _, tc := range []struct {
		name     string
		first    bool
		optional []string
		want     []string
	}{
		{"all", false, []string{"3"}, []string{"#123 ended: succeeded", "#2 ended: succeeded", "heavy 3 (optional) still going: queued"}},
		{"first", true, nil, []string{"#123 ended: succeeded", "#2 still going: queued"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fakeHeavy(t)
			cwd := t.TempDir()
			store := jobs.NewStore(cwd)
			service := NewService(Options{Launcher: &finishingLauncher{}})
			parked := suspendedTurn(t, service, cwd)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			if _, err := service.Park(ctx, ParkRequest{Store: store, JobID: parked.ID, Follower: true, Handles: []string{"2"}, Optional: tc.optional, First: tc.first}); err != nil {
				t.Fatal(err)
			}
			res, code, err := service.Follow(ctx, WaitRequest{JobID: parked.ID, CWD: cwd})
			if err != nil || code != WaitExitFinished {
				t.Fatalf("follow: %v exit %d", err, code)
			}
			prompt, err := store.ReadPrompt(res.Metadata.JobID)
			if err != nil {
				t.Fatal(err)
			}
			for _, want := range tc.want {
				if !strings.Contains(prompt, want) {
					t.Fatalf("missing %q in resume prompt %q", want, prompt)
				}
			}
		})
	}
}

func TestCancelledResumeCanBeFollowedAgain(t *testing.T) {
	for _, created := range []bool{false, true} {
		t.Run(fmt.Sprintf("created=%v", created), func(t *testing.T) {
			fakeHeavy(t)
			launcher := &finishingLauncher{}
			service := NewService(Options{Launcher: launcher})
			cwd := t.TempDir()
			store := jobs.NewStore(cwd)
			parked := suspendedTurn(t, service, cwd)
			req := WaitRequest{JobID: parked.ID, CWD: cwd}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var err error
			if created {
				// Executable resolution runs after creation, just before spawn.
				first := NewService(Options{Launcher: launcher, Executable: func() (string, error) {
					cancel()
					return "fake", nil
				}})
				_, _, err = first.Follow(ctx, req)
			} else {
				// Cancel between the follower's last context check and launch.
				cancel()
				_, err = service.resumeTurn(ctx, store, parked, parked.Session(), cwd, false, "resume")
			}
			if !errors.Is(err, context.Canceled) || launcher.count() != 0 {
				t.Fatalf("cancel: %v, started %d", err, launcher.count())
			}
			open, err := service.OpenContinuations(t.Context())
			if err != nil || len(open) != 1 || open[0].Metadata.JobID != parked.ID {
				t.Fatalf("missing interrupted turn: %#v %v", open, err)
			}
			claim := open[0].Resume
			if created != (claim != nil) || claim != nil && claim.Failed != "" {
				t.Fatalf("resume claim after cancellation: %+v", claim)
			}
			ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
			defer stop()
			res, code, err := service.Follow(ctx, req)
			if err != nil || code != WaitExitFinished || launcher.count() != 1 || created && res.Metadata.JobID != claim.Job {
				t.Fatalf("follow again: %v exit %d job %s, started %d", err, code, res.Metadata.JobID, launcher.count())
			}
			if open, err := service.OpenContinuations(ctx); err != nil || len(open) != 0 {
				t.Fatalf("still parked after recovery: %#v %v", open, err)
			}
		})
	}
}

func TestFailedResumeStaysListedAndIsNotRelaunched(t *testing.T) {
	fakeHeavy(t)
	cwd := t.TempDir()
	calls := 0
	service := NewService(Options{Launcher: mailboxLauncher{start: func(jobs.Job) error {
		calls++
		return os.ErrPermission
	}}})
	parked := suspendedTurn(t, service, cwd)
	for range 2 {
		if _, code, err := service.Follow(t.Context(), WaitRequest{JobID: parked.ID, CWD: cwd}); code != WaitExitRefused || err == nil || calls != 1 {
			t.Fatalf("follow: %v exit %d, %d starts", err, code, calls)
		}
		open, err := service.OpenContinuations(t.Context())
		if err != nil || len(open) != 1 || open[0].Metadata.JobID != parked.ID || open[0].Resume == nil || !strings.Contains(open[0].Resume.Failed, os.ErrPermission.Error()) {
			t.Fatalf("missing failed claim: %#v %v", open, err)
		}
	}
}

func TestAResumeClaimLeftByADeadFollowerIsStartedOnce(t *testing.T) {
	fakeHeavy(t)
	followInterval, claimerPollEvery = 20*time.Millisecond, 20*time.Millisecond
	t.Cleanup(func() { followInterval, claimerPollEvery = 2*time.Second, time.Second })
	launcher := &finishingLauncher{}
	service := NewService(Options{Launcher: launcher, Executable: func() (string, error) { return "fake", nil }})
	cwd := t.TempDir()
	parked := suspendedTurn(t, service, cwd)

	// A follower claimed the resume and created its job, then died before spawning it.
	dead := exec.Command("true")
	if err := dead.Run(); err != nil {
		t.Fatal(err)
	}
	gone := jobs.ProcessIdentity{PID: dead.Process.Pid}
	store := jobs.NewStore(cwd)
	next, err := jobs.NewJobID()
	if err != nil {
		t.Fatal(err)
	}
	if err := store.ClaimResume(parked.ID, jobs.ResumeClaim{Session: parked.Session(), Turn: parked.ID, Job: next, CWD: cwd, Claimer: &gone, ClaimedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := store.ClaimResume(parked.ID, jobs.ResumeClaim{Job: "other"}); !errors.Is(err, jobs.ErrClaimed) {
		t.Fatalf("second claim %v, want ErrClaimed", err)
	}
	if _, err := store.CreateWithID(next, cwd, jobs.ExecSpec{Agent: "codex", Resume: parked.Session()}, "resume"); err != nil {
		t.Fatal(err)
	}
	res, code, err := service.Follow(context.Background(), WaitRequest{JobID: parked.ID, CWD: cwd})
	if err != nil || code != WaitExitFinished || res.Metadata.JobID != next {
		t.Fatalf("follow %v exit %d job %s", err, code, res.Metadata.JobID)
	}
	if launcher.count() != 1 || launcher.started[0].ID != next {
		t.Fatalf("started %#v, want the claimed job once", launcher.started)
	}
}

func TestATurnThatFinishesDropsItsWaitSetAndHandsBackItsReport(t *testing.T) {
	fakeHeavy(t)
	service := NewService(Options{Launcher: &fakeLauncher{}, Executable: func() (string, error) { return "fake", nil }})
	cwd := t.TempDir()
	launched, err := service.Launch(context.Background(), normalizedDelegation(t, input.Delegation{Agent: "codex", Model: "astra", CWD: cwd, TaskText: "work", Returns: "handoff"}))
	if err != nil {
		t.Fatal(err)
	}
	store, id := jobs.NewStore(cwd), launched.Metadata.JobID
	if _, err := service.Park(context.Background(), ParkRequest{Store: store, JobID: id, Handles: []string{"7"}}); err != nil {
		t.Fatal(err)
	}
	report := filepath.Join(t.TempDir(), "handoff.md")
	if err := os.WriteFile(report, []byte("Item: x\nBranch: y\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	receipt, err := service.Finish(store, id, report)
	if err != nil || receipt.Dropped != 1 || receipt.Report.Kind != "handoff" {
		t.Fatalf("finish %#v %v", receipt, err)
	}
	if _, err := service.Park(context.Background(), ParkRequest{Store: store, JobID: id, Handles: []string{"8"}}); err == nil {
		t.Fatal("a finished turn parked again")
	}
	job, _ := store.Load(id)
	if err := FinishJob(store, job, result.Result{Status: result.StatusSuccess}); err != nil {
		t.Fatal(err)
	}
	res, err := service.JobRecord(context.Background(), JobRequest{JobID: id})
	if err != nil || res.TurnEnd == nil || res.TurnEnd.Kind != jobs.TurnFinished || res.TurnEnd.Report == nil || res.TurnEnd.Report.Text != "Item: x\nBranch: y\n" {
		t.Fatalf("record %#v %v", res.TurnEnd, err)
	}
	// The report outlives its file.
	if err := os.Remove(report); err != nil {
		t.Fatal(err)
	}
	if res, _ = service.JobRecord(context.Background(), JobRequest{JobID: id}); res.TurnEnd.Report == nil {
		t.Fatal("report lost with its file")
	}
}

func TestACallerKeyStartsOneTurn(t *testing.T) {
	launcher := &fakeLauncher{}
	service := NewService(Options{Launcher: launcher, Executable: func() (string, error) { return "fake", nil }})
	cwd := t.TempDir()
	delegation := normalizedDelegation(t, input.Delegation{Agent: "codex", Model: "astra", CWD: cwd, TaskText: "judge it", Key: "judge:ev-1:motion:" + cwd})
	first, err := service.Launch(context.Background(), delegation)
	if err != nil || first.KeyReused {
		t.Fatalf("first launch %#v %v", first, err)
	}
	launcher.job = jobs.Job{}
	again, err := service.Launch(context.Background(), delegation)
	if err != nil || !again.KeyReused || again.Metadata.JobID != first.Metadata.JobID || launcher.job.ID != "" {
		t.Fatalf("relaunch %#v %v started %q", again.Metadata, err, launcher.job.ID)
	}
	if again.Metadata.WaitCommand != "peeragent wait "+first.Metadata.JobID {
		t.Fatalf("wait command %q", again.Metadata.WaitCommand)
	}
}

func TestATurnWhoseFolderWasRemovedIsRefusedOrContinuedFresh(t *testing.T) {
	heavyDir := fakeHeavy(t)
	followInterval = 20 * time.Millisecond
	t.Cleanup(func() { followInterval = 2 * time.Second })
	launcher := &finishingLauncher{}
	service := NewService(Options{Launcher: launcher, Executable: func() (string, error) { return "fake", nil }})
	cwd := filepath.Join(t.TempDir(), "worktree")
	if err := os.Mkdir(cwd, 0o755); err != nil {
		t.Fatal(err)
	}
	parked := suspendedTurn(t, service, cwd)
	if err := os.WriteFile(filepath.Join(heavyDir, "ended-123"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(cwd); err != nil {
		t.Fatal(err)
	}
	_, code, err := service.Follow(context.Background(), WaitRequest{JobID: parked.ID})
	if code != WaitExitRefused || err == nil || !strings.Contains(err.Error(), "--fresh-in") || launcher.count() != 0 {
		t.Fatalf("follow into a removed folder: exit %d %v (started %d)", code, err, launcher.count())
	}
	replacement := t.TempDir()
	res, code, err := service.Follow(context.Background(), WaitRequest{JobID: parked.ID, FreshIn: replacement})
	if err != nil || code != WaitExitFinished || launcher.count() != 1 {
		t.Fatalf("fresh continuation: exit %d %v (started %d)", code, err, launcher.count())
	}
	fresh := launcher.started[0]
	if fresh.Spec.Resume != "" || fresh.CWD != replacement || fresh.Origin == nil || fresh.Origin.ID != parked.ID || len(fresh.InboxSources) == 0 || fresh.InboxSources[0].JobID != parked.ID {
		t.Fatalf("fresh job %#v", fresh)
	}
	prompt, _ := jobs.NewStore(replacement).ReadPrompt(fresh.ID)
	if !strings.Contains(prompt, "build the thing") || !strings.Contains(prompt, "was removed") {
		t.Fatalf("fresh prompt %q", prompt)
	}
	if res.Metadata.JobID != fresh.ID {
		t.Fatalf("hand-off from %s, want %s", res.Metadata.JobID, fresh.ID)
	}
}

func TestALaunchOutsideGitKeepsItsRecordWhenItsFolderIsRemoved(t *testing.T) {
	service := NewService(Options{Launcher: &fakeLauncher{}, Executable: func() (string, error) { return "fake", nil }})
	cwd := filepath.Join(t.TempDir(), "scratch")
	if err := os.Mkdir(cwd, 0o755); err != nil {
		t.Fatal(err)
	}
	launched, err := service.Launch(context.Background(), normalizedDelegation(t, input.Delegation{Agent: "codex", Model: "astra", CWD: cwd, TaskText: "work"}))
	if err != nil {
		t.Fatal(err)
	}
	store := jobs.NewStore(cwd)
	job, _ := store.Load(launched.Metadata.JobID)
	if err := FinishJob(store, job, result.Result{Status: result.StatusSuccess, Summary: "kept"}); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(cwd); err != nil {
		t.Fatal(err)
	}
	res, err := service.JobRecord(context.Background(), JobRequest{JobID: job.ID})
	if err != nil || res.Status != result.StatusSuccess || res.Metadata.IndexedOnly || res.Summary != "kept" || res.TurnEnd == nil {
		t.Fatalf("record after removal %#v %v", res, err)
	}
	// The agent's last inbox check after its folder went reads its mailbox where the record lives.
	mailbox, err := jobs.Store{Root: filepath.Dir(filepath.Dir(job.LogPath))}.Mailbox(job.ID)
	if err != nil || mailbox.UnreadCount() != 0 {
		t.Fatalf("inbox after removal: %v", err)
	}
	if _, err := os.Stat(cwd); !os.IsNotExist(err) {
		t.Fatalf("removed folder made again: %v", err)
	}
}

func TestParkTakesEachRunnersHandleForms(t *testing.T) {
	for raw, want := range map[string]RunnerHandle{
		"heavy:124bcd616fc04d5ab21a11891f75cc55": {Kind: RunnerHeavy, Handle: "124bcd616fc04d5ab21a11891f75cc55"},
		"#197233":                                {Kind: RunnerHeavy, Handle: "197233"},
		"197233":                                 {Kind: RunnerHeavy, Handle: "197233"},
		"pid:4242":                               {Kind: RunnerHeavy, Handle: "pid:4242"},
		"/storage/scratch/x/build.exit":          {Kind: RunnerHeavy, Handle: "/storage/scratch/x/build.exit"},
	} {
		got, err := ParseRunnerHandle(raw)
		if err != nil || got.Kind != want.Kind || got.Handle != want.Handle || got.Given != raw {
			t.Fatalf("%s: %#v %v", raw, got, err)
		}
	}
	for _, other := range []string{"bench-queue:steamdeck:6716", "screenshot:20261214-050000-aaaa"} {
		if _, err := ParseRunnerHandle(other); err == nil || !strings.Contains(err.Error(), "heavy --machine steamdeck") {
			t.Fatalf("%s: a handle heavy does not own was taken: %v", other, err)
		}
	}
}

func TestATurnWhoseSessionWentOnByHandIsNeitherListedNorResumedAgain(t *testing.T) {
	fakeHeavy(t)
	followInterval = 20 * time.Millisecond
	t.Cleanup(func() { followInterval = 2 * time.Second })
	launcher := &finishingLauncher{}
	service := NewService(Options{Launcher: launcher, Executable: func() (string, error) { return "fake", nil }})
	cwd := t.TempDir()
	parked := suspendedTurn(t, service, cwd)
	// Someone resumed the session by hand, with no claim on the parked turn.
	byHand, err := service.Launch(context.Background(), normalizedDelegation(t, input.Delegation{Agent: "codex", Model: "astra", CWD: cwd, TaskText: "carry on", Resume: parked.Session()}))
	if err != nil {
		t.Fatal(err)
	}
	if launcher.count() != 1 {
		t.Fatalf("%d jobs started by hand", launcher.count())
	}
	open, err := service.OpenContinuations(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, each := range open {
		if each.Metadata.JobID == parked.ID {
			t.Fatalf("a turn whose session went on is still listed as parked")
		}
	}
	res, code, err := service.Follow(context.Background(), WaitRequest{JobID: parked.ID, CWD: cwd})
	if err != nil || code != WaitExitFinished || res.Metadata.JobID != byHand.Metadata.JobID || launcher.count() != 1 {
		t.Fatalf("follow: %v exit %d job %s, started %d", err, code, res.Metadata.JobID, launcher.count())
	}
	rows, err := service.SessionJobs(context.Background(), parked.Session())
	if err != nil || len(rows) != 2 || rows[0].ResumedBy != byHand.Metadata.JobID {
		t.Fatalf("lineage %#v %v", rows, err)
	}
}

func TestFollowerFollowsManualResumeDuringWait(t *testing.T) {
	dir := fakeHeavy(t)
	launcher := &finishingLauncher{}
	service := NewService(Options{Launcher: launcher})
	cwd := t.TempDir()
	parked := suspendedTurn(t, service, cwd)
	// The follower has read the unclaimed turn and is about to wait. Finish
	// a manual resume before letting the parked member end.
	var manual string
	res, code, err := service.Follow(t.Context(), WaitRequest{JobID: parked.ID, CWD: cwd, Say: func(string) {
		if manual != "" {
			return
		}
		byHand, err := service.Launch(t.Context(), normalizedDelegation(t, input.Delegation{
			Agent: "codex", Model: "astra", CWD: cwd, TaskText: "carry on", Resume: parked.Session(),
		}))
		if err != nil {
			t.Fatal(err)
		}
		manual = byHand.Metadata.JobID
		if err := os.WriteFile(filepath.Join(dir, "ended-123"), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}})
	if err != nil || code != WaitExitFinished || manual == "" || res.Metadata.JobID != manual || launcher.count() != 1 {
		t.Fatalf("follow: %v exit %d job %s, want manual job %s only, started %d", err, code, res.Metadata.JobID, manual, launcher.count())
	}
}

type busyPoolExecutor struct{ calls int }

func (e *busyPoolExecutor) Execute(_ context.Context, d input.Delegation) (executil.Result, error) {
	e.calls++
	if e.calls == 1 {
		return executil.Result{ExitCode: 1}, fmt.Errorf("account pool: %w", jobs.ErrLockBusy)
	}
	return executil.Result{AgentSession: d.Resume, Stdout: "continued"}, nil
}

func TestFollowerKeepsOneResumeThroughBusyPool(t *testing.T) {
	fakeHeavy(t)
	cwd := t.TempDir()
	executor := &busyPoolExecutor{}
	worker := NewService(Options{Executor: executor})
	launches := 0
	launcher := mailboxLauncher{start: func(job jobs.Job) error {
		launches++
		res, _, _ := worker.DelegateWithExecution(context.Background(), input.Delegation{Agent: job.Spec.Agent, CWD: cwd, Resume: job.Session(), ResumeOf: job.ResumeOf})
		res.Metadata.Version = "worker-version"
		return FinishJob(jobs.NewStore(cwd), job, res)
	}}
	service := NewService(Options{Launcher: launcher})
	parked := suspendedTurn(t, service, cwd)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	res, code, err := service.Follow(ctx, WaitRequest{JobID: parked.ID, CWD: cwd})
	if err != nil || code != WaitExitFinished || launches != 1 || executor.calls != 2 || res.Metadata.AgentSession != parked.Session() {
		t.Fatalf("follow: %v exit %d, %d launches, %d attempts, result %s", err, code, launches, executor.calls, res.Summary)
	}
	encoded, err := result.FormatJSON(res)
	if err != nil || res.Metadata.Version != "worker-version" || !strings.Contains(string(encoded), `"version":"worker-version"`) || !strings.Contains(result.FormatText(res), "version: worker-version") {
		t.Fatalf("worker version lost: %s (%v)", encoded, err)
	}
}
