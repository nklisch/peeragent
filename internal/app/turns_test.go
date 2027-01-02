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
	t.Cleanup(func() { _ = jobs.CloseContinuation(id) })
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
	if resumed.Origin == nil || resumed.Origin.ID != parked.ID {
		t.Fatalf("follower lost assignment of %s: %+v", parked.ID, resumed.Origin)
	}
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
	dead := exec.Command("heavy", "wait", "--json", "123")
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
		if err := jobs.NewStore(cwd).WriteReport(job.ID, jobs.TurnReport{Kind: "handoff", Text: "done", At: time.Now()}); err != nil {
			return err
		}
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

type blockingFinishingLauncher struct {
	finishingLauncher
}

type noopWorker struct{}

func (noopWorker) Wait() (int, error) { return 0, nil }

func (l *blockingFinishingLauncher) Start(executable string, job jobs.Job) (JobWorker, error) {
	if err := l.Launch(executable, job); err != nil {
		return nil, err
	}
	return noopWorker{}, nil
}

// P2 proof 1 (async and foreground): resuming a parked turn's session by hand
// writes a manual resume claim naming the hand job, the follower follows it
// once the member ends, and no other job of the session is created.
func TestManualResumeWritesManualClaimAsyncAndForeground(t *testing.T) {
	for _, mode := range []string{"async", "foreground"} {
		t.Run(mode, func(t *testing.T) {
			dir := fakeHeavy(t)
			launcher := &blockingFinishingLauncher{}
			service := NewService(Options{
				Launcher:         launcher,
				BlockingLauncher: launcher,
				Executable:       func() (string, error) { return "fake", nil },
			})
			cwd := t.TempDir()
			parked := suspendedTurn(t, service, cwd)
			store := jobs.NewStore(cwd)

			delegation := normalizedDelegation(t, input.Delegation{
				Agent: "codex", Model: "astra", CWD: cwd, TaskText: "carry on", Resume: parked.Session(),
			})
			var handID string
			if mode == "async" {
				byHand, err := service.Launch(t.Context(), delegation)
				if err != nil {
					t.Fatal(err)
				}
				handID = byHand.Metadata.JobID
			} else {
				byHand, worker, err := service.LaunchBlocking(t.Context(), delegation)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := worker.Wait(); err != nil {
					t.Fatal(err)
				}
				handID = byHand.Metadata.JobID
			}

			claim, err := store.ReadResumeClaim(parked.ID)
			if err != nil || claim == nil {
				t.Fatalf("claim missing: %+v err=%v", claim, err)
			}
			if claim.Job != handID || !claim.Manual || claim.Failed != "" {
				t.Fatalf("claim = %+v, want Job=%s Manual=true Failed=''", claim, handID)
			}

			// End the parked member and let a follower run: it follows the hand job
			// and creates no second job of the session.
			if err := os.WriteFile(filepath.Join(dir, "ended-123"), nil, 0o644); err != nil {
				t.Fatal(err)
			}
			res, code, err := service.Follow(t.Context(), WaitRequest{JobID: parked.ID, CWD: cwd})
			if err != nil || code != WaitExitFinished || res.Metadata.JobID != handID || launcher.count() != 1 {
				t.Fatalf("follow: %v exit %d job %s, want %s only, launches=%d", err, code, res.Metadata.JobID, handID, launcher.count())
			}
			rows, err := service.SessionJobs(t.Context(), parked.Session())
			if err != nil || len(rows) != 2 || rows[0].ResumedBy != handID {
				t.Fatalf("session jobs = %+v err=%v", rows, err)
			}
		})
	}
}

// P2 proof 2: a suspended turn followed by a finished job is no longer the
// session's latest job, so a later manual resume writes no new claim on it and
// is not refused.
func TestLaterResumeDoesNotClaimEarlierSuspendedTurn(t *testing.T) {
	fakeHeavy(t)
	launcher := &finishingLauncher{}
	service := NewService(Options{Launcher: launcher, Executable: func() (string, error) { return "fake", nil }})
	cwd := t.TempDir()
	parked := suspendedTurn(t, service, cwd)
	store := jobs.NewStore(cwd)

	// Simulate an older session where a finished job followed the suspended turn
	// (leaving the suspended turn's claim empty or naming that first resume).
	first, err := service.Launch(t.Context(), normalizedDelegation(t, input.Delegation{
		Agent: "codex", Model: "astra", CWD: cwd, TaskText: "first resume", Resume: parked.Session(),
	}))
	if err != nil {
		t.Fatal(err)
	}
	firstClaim, err := store.ReadResumeClaim(parked.ID)
	if err != nil || firstClaim == nil || firstClaim.Job != first.Metadata.JobID {
		t.Fatalf("first claim = %+v err=%v", firstClaim, err)
	}

	// A second resume after the finished job must not be refused and must not
	// overwrite the earlier suspended turn's claim.
	second, err := service.Launch(t.Context(), normalizedDelegation(t, input.Delegation{
		Agent: "codex", Model: "astra", CWD: cwd, TaskText: "second resume", Resume: parked.Session(),
	}))
	if err != nil || second.Status != result.StatusRunning {
		t.Fatalf("second resume refused: %+v err=%v", second, err)
	}
	afterClaim, err := store.ReadResumeClaim(parked.ID)
	if err != nil || afterClaim == nil || afterClaim.Job != first.Metadata.JobID {
		t.Fatalf("earlier turn claim changed to %+v, want %s", afterClaim, first.Metadata.JobID)
	}

	// Also verify when the earlier suspended turn had no claim at all (pre-claim
	// session history): a later resume after the finished job leaves it unclaimed.
	if err := store.WithJobLock(parked.ID, func() error { return store.ClearResumeClaim(parked.ID, first.Metadata.JobID) }); err != nil {
		t.Fatal(err)
	}
	third, err := service.Launch(t.Context(), normalizedDelegation(t, input.Delegation{
		Agent: "codex", Model: "astra", CWD: cwd, TaskText: "third resume", Resume: parked.Session(),
	}))
	if err != nil || third.Status != result.StatusRunning {
		t.Fatalf("third resume refused: %+v err=%v", third, err)
	}
	stillNone, err := store.ReadResumeClaim(parked.ID)
	if err != nil || stillNone != nil {
		t.Fatalf("earlier unclaimed suspended turn got claim %+v, want nil", stillNone)
	}
}

// P2 proof 3: a manual resume refused before its job folder exists (bad option
// or missing account) leaves the turn parked and unclaimed; one whose job
// folder was created before failure keeps the claim naming that job.
func TestManualResumeFailureReleaseBeforeAndAfterJobCreation(t *testing.T) {
	fakeHeavy(t)
	t.Run("refused before job exists leaves turn parked and unclaimed", func(t *testing.T) {
		t.Setenv("PEERAGENT_STATE_DIR", t.TempDir())
		service := NewService(Options{Launcher: &finishingLauncher{}, Executable: func() (string, error) { return "fake", nil }})
		cwd := t.TempDir()
		parked := suspendedTurn(t, service, cwd)
		store := jobs.NewStore(cwd)

		// Bad effort option triggers failure in resumeOptions before store.CreateWithID.
		badOpt := input.Delegation{
			Agent: "codex", Model: "astra", Effort: "bogus", InheritModel: true,
			CWD: cwd, TaskText: "carry on", Resume: parked.Session(),
		}
		if _, err := service.Launch(t.Context(), badOpt); err == nil {
			t.Fatal("expected bad option refusal")
		}
		if claim, err := store.ReadResumeClaim(parked.ID); err != nil || claim != nil {
			t.Fatalf("bad option left claim %+v err=%v, want nil", claim, err)
		}
		open, err := service.OpenContinuations(t.Context())
		if err != nil || len(open) != 1 || open[0].Metadata.JobID != parked.ID {
			t.Fatalf("turn left parked list after pre-creation refusal: %+v err=%v", open, err)
		}

		// Missing account triggers failure in checkAccount before store.CreateWithID.
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
		missingAcct := normalizedDelegation(t, input.Delegation{
			Agent: "codex", Model: "astra", Account: "no-such-account",
			CWD: cwd, TaskText: "carry on", Resume: parked.Session(),
		})
		if _, err := service.Launch(t.Context(), missingAcct); err == nil {
			t.Fatal("expected missing account refusal")
		}
		if claim, err := store.ReadResumeClaim(parked.ID); err != nil || claim != nil {
			t.Fatalf("missing account left claim %+v err=%v, want nil", claim, err)
		}
		open, err = service.OpenContinuations(t.Context())
		if err != nil || len(open) != 1 || open[0].Metadata.JobID != parked.ID {
			t.Fatalf("turn left parked list after missing-account refusal: %+v err=%v", open, err)
		}
	})

	t.Run("failure after job folder exists keeps claim naming it", func(t *testing.T) {
		var createdID string
		failStart := mailboxLauncher{start: func(job jobs.Job) error {
			createdID = job.ID
			return errors.New("spawn failed")
		}}
		service := NewService(Options{Launcher: failStart, Executable: func() (string, error) { return "fake", nil }})
		cwd := t.TempDir()
		parked := suspendedTurn(t, service, cwd)
		store := jobs.NewStore(cwd)

		res, err := service.Launch(t.Context(), normalizedDelegation(t, input.Delegation{
			Agent: "codex", Model: "astra", CWD: cwd, TaskText: "carry on", Resume: parked.Session(),
		}))
		if err == nil || createdID == "" || res.Metadata.JobID != createdID {
			t.Fatalf("expected post-creation failure for %s, got res=%+v err=%v", createdID, res, err)
		}
		claim, err := store.ReadResumeClaim(parked.ID)
		if err != nil || claim == nil || claim.Job != createdID || !claim.Manual || claim.Claimer != nil {
			t.Fatalf("post-creation failure claim = %+v err=%v, want Job=%s Manual=true Claimer=nil", claim, err, createdID)
		}
	})
}

// P2 proof 4: a manual resume while a follower's claim names another job is
// refused naming that job; with --allow-concurrent-session it launches and
// leaves the follower's claim untouched. A failed claim is replaced by a
// manual resume.
func TestManualResumeRespectsExistingClaimAndConcurrentOverride(t *testing.T) {
	fakeHeavy(t)
	launcher := &finishingLauncher{}
	service := NewService(Options{Launcher: launcher, Executable: func() (string, error) { return "fake", nil }})
	cwd := t.TempDir()
	parked := suspendedTurn(t, service, cwd)
	store := jobs.NewStore(cwd)

	followerJob := "20261219T000000Z-f0110000"
	self := jobs.IdentifyProcess(os.Getpid())
	existing := jobs.ResumeClaim{
		Session: parked.Session(), Turn: parked.ID, Job: followerJob, CWD: cwd,
		Claimer: &self, ClaimedAt: time.Now().UTC(),
	}
	if err := store.WithJobLock(parked.ID, func() error { return store.ClaimResume(parked.ID, existing) }); err != nil {
		t.Fatal(err)
	}

	// Refused without override, saying which job has the turn but not its whole id.
	res, err := service.Launch(t.Context(), normalizedDelegation(t, input.Delegation{
		Agent: "codex", Model: "astra", CWD: cwd, TaskText: "carry on", Resume: parked.Session(),
	}))
	if err == nil || res.Metadata.ExitCode != 2 || strings.Contains(err.Error(), followerJob) || !strings.Contains(err.Error(), "f0110000") || launcher.count() != 0 {
		t.Fatalf("expected refusal naming the end of %s, got res=%+v err=%v launches=%d", followerJob, res, err, launcher.count())
	}

	// With --allow-concurrent-session, launches and leaves follower's claim intact.
	overridden, err := service.Launch(t.Context(), normalizedDelegation(t, input.Delegation{
		Agent: "codex", Model: "astra", CWD: cwd, TaskText: "carry on", Resume: parked.Session(),
		AllowConcurrentSession: true,
	}))
	if err != nil || overridden.Status != result.StatusRunning || launcher.count() != 1 {
		t.Fatalf("concurrent override launch: res=%+v err=%v launches=%d", overridden, err, launcher.count())
	}
	after, err := store.ReadResumeClaim(parked.ID)
	if err != nil || after == nil || after.Job != followerJob || after.Manual {
		t.Fatalf("follower claim modified by concurrent override: %+v err=%v", after, err)
	}

	// Replacing a failed claim with a manual resume succeeds and takes over.
	parked2 := suspendedTurn(t, service, t.TempDir())
	store2 := jobs.NewStore(parked2.CWD)
	failedClaim := jobs.ResumeClaim{
		Session: parked2.Session(), Turn: parked2.ID, Job: "20261219T000000Z-bad00000", CWD: parked2.CWD,
		Failed: "permission denied", ClaimedAt: time.Now().UTC(),
	}
	if err := store2.WithJobLock(parked2.ID, func() error { return store2.ClaimResume(parked2.ID, failedClaim) }); err != nil {
		t.Fatal(err)
	}
	recovered, err := service.Launch(t.Context(), normalizedDelegation(t, input.Delegation{
		Agent: "codex", Model: "astra", CWD: parked2.CWD, TaskText: "recover", Resume: parked2.Session(),
	}))
	if err != nil || recovered.Status != result.StatusRunning {
		t.Fatalf("failed claim recovery launch: res=%+v err=%v", recovered, err)
	}
	replaced, err := store2.ReadResumeClaim(parked2.ID)
	if err != nil || replaced == nil || replaced.Job != recovered.Metadata.JobID || !replaced.Manual || replaced.Failed != "" {
		t.Fatalf("failed claim not replaced: %+v err=%v", replaced, err)
	}
}

func writeFakeMarker(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestFailedFirstOfThreeWakesTurnWithOpenHandlesAndAllModeWaits(t *testing.T) {
	followInterval, claimerPollEvery = 20*time.Millisecond, 20*time.Millisecond
	t.Cleanup(func() { followInterval, claimerPollEvery = 2*time.Second, time.Second })

	t.Run("default wakes once on first failure across concurrent followers", func(t *testing.T) {
		heavyDir := fakeHeavy(t)
		for _, h := range []string{"101", "102", "103"} {
			writeFakeMarker(t, heavyDir, "held-"+h, "")
		}
		cwd := t.TempDir()
		parked := suspendedTurnWithHandles(t, cwd, []string{"101", "102", "103"}, nil, false)
		launcher := &finishingLauncher{}
		service := NewService(Options{Launcher: launcher, Executable: func() (string, error) { return "fake", nil }})

		writeFakeMarker(t, heavyDir, "failed-101", "1\nerror: test_first_failed\n")

		var wg sync.WaitGroup
		results := make([]result.Result, 3)
		codes := make([]int, 3)
		for i := range results {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()
				res, code, err := service.Follow(ctx, WaitRequest{JobID: parked.ID, CWD: cwd})
				if err != nil {
					t.Errorf("follower %d: %v", i, err)
				}
				results[i], codes[i] = res, code
			}(i)
		}
		wg.Wait()

		if launcher.count() != 1 {
			t.Fatalf("got %d resumes, want exactly 1", launcher.count())
		}
		prompt, err := jobs.NewStore(cwd).ReadPrompt(launcher.started[0].ID)
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{
			"heavy:101",
			"heavy job #101 ended: failed (exit 1)",
			"error: test_first_failed",
			"heavy job #102 still going",
			"heavy job #103 still going",
			"Still open: heavy:102, heavy:103",
			"peeragent park heavy:102 heavy:103",
		} {
			if !strings.Contains(prompt, want) {
				t.Fatalf("missing %q in resume prompt:\n%s", want, prompt)
			}
		}
		for i, code := range codes {
			if code != WaitExitFinished || results[i].Metadata.JobID != launcher.started[0].ID {
				t.Fatalf("follower %d got code=%d job=%s", i, code, results[i].Metadata.JobID)
			}
		}
	})

	t.Run("park --all waits for every required handle despite failure", func(t *testing.T) {
		heavyDir := fakeHeavy(t)
		for _, h := range []string{"111", "112", "113"} {
			writeFakeMarker(t, heavyDir, "held-"+h, "")
		}
		cwd := t.TempDir()
		store := jobs.NewStore(cwd)
		setup := NewService(Options{Launcher: &fakeLauncher{}, Executable: func() (string, error) { return "fake", nil }})
		launched, err := setup.Launch(t.Context(), normalizedDelegation(t, input.Delegation{
			Agent: "codex", Model: "astra", Effort: "high", CWD: cwd, TaskText: "work", Returns: "handoff",
		}))
		if err != nil {
			t.Fatal(err)
		}
		id := launched.Metadata.JobID
		if err := RecordJobProgress(store, id, executil.Progress{Event: "thread.started", AgentSession: "sess-" + id}); err != nil {
			t.Fatal(err)
		}
		receipt, err := setup.Park(t.Context(), ParkRequest{Store: store, JobID: id, Handles: []string{"111", "112", "113"}, All: true})
		if err != nil || receipt.Mode != jobs.WaitEvery {
			t.Fatalf("park --all receipt=%+v err=%v", receipt, err)
		}
		job, _ := store.Load(id)
		if err := FinishJob(store, job, result.Result{Status: result.StatusSuccess, Summary: "parked", Metadata: result.Metadata{AgentSession: job.Session()}}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = jobs.CloseContinuation(id) })

		writeFakeMarker(t, heavyDir, "failed-111", "1\nerror: one_failed\n")
		launcher := &finishingLauncher{}
		service := NewService(Options{Launcher: launcher, Executable: func() (string, error) { return "fake", nil }})

		done := make(chan int, 1)
		go func() {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			_, code, err := service.Follow(ctx, WaitRequest{JobID: id, CWD: cwd})
			if err != nil {
				t.Errorf("follow: %v", err)
			}
			done <- code
		}()
		// Still waiting while 112 and 113 are held.
		select {
		case code := <-done:
			t.Fatalf("park --all woke early with code %d while 112 and 113 were still open", code)
		case <-time.After(150 * time.Millisecond):
		}
		writeFakeMarker(t, heavyDir, "ended-112", "")
		writeFakeMarker(t, heavyDir, "ended-113", "")
		select {
		case code := <-done:
			if code != WaitExitFinished || launcher.count() != 1 {
				t.Fatalf("code=%d count=%d", code, launcher.count())
			}
		case <-time.After(5 * time.Second):
			t.Fatal("park --all did not wake after all handles ended")
		}
		prompt, _ := store.ReadPrompt(launcher.started[0].ID)
		for _, want := range []string{"#111 ended: failed (exit 1)", "#112 ended: succeeded", "#113 ended: succeeded"} {
			if !strings.Contains(prompt, want) {
				t.Fatalf("missing %q in prompt:\n%s", want, prompt)
			}
		}
	})
}

func TestCancelledOrReplacedMemberDoesNotWakeEarly(t *testing.T) {
	followInterval, claimerPollEvery = 20*time.Millisecond, 20*time.Millisecond
	t.Cleanup(func() { followInterval, claimerPollEvery = 2*time.Second, time.Second })

	heavyDir := fakeHeavy(t)
	for _, h := range []string{"201", "202", "203"} {
		writeFakeMarker(t, heavyDir, "held-"+h, "")
	}
	cwd := t.TempDir()
	parked := suspendedTurnWithHandles(t, cwd, []string{"201", "202", "203"}, nil, false)
	launcher := &finishingLauncher{}
	service := NewService(Options{Launcher: launcher, Executable: func() (string, error) { return "fake", nil }})

	writeFakeMarker(t, heavyDir, "cancelled-201", "replaced by newer job")
	done := make(chan int, 1)
	go func() {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		_, code, err := service.Follow(ctx, WaitRequest{JobID: parked.ID, CWD: cwd})
		if err != nil {
			t.Errorf("follow: %v", err)
		}
		done <- code
	}()

	select {
	case code := <-done:
		t.Fatalf("cancelled/replaced handle woke turn early (code %d)", code)
	case <-time.After(150 * time.Millisecond):
	}
	writeFakeMarker(t, heavyDir, "ended-202", "")
	writeFakeMarker(t, heavyDir, "ended-203", "")
	select {
	case code := <-done:
		if code != WaitExitFinished || launcher.count() != 1 {
			t.Fatalf("code=%d count=%d", code, launcher.count())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("turn did not wake once remaining handles ended")
	}
	prompt, _ := jobs.NewStore(cwd).ReadPrompt(launcher.started[0].ID)
	for _, want := range []string{"#201 ended: cancelled (exit 143)", "replaced by newer job", "#202 ended: succeeded", "#203 ended: succeeded"} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("missing %q in prompt:\n%s", want, prompt)
		}
	}
	if strings.Contains(prompt, "Woken early") {
		t.Fatalf("unexpected early wake wording for cancelled handle:\n%s", prompt)
	}
}

func TestTwoFailuresWakeOncePerFailure(t *testing.T) {
	followInterval, claimerPollEvery = 20*time.Millisecond, 20*time.Millisecond
	t.Cleanup(func() { followInterval, claimerPollEvery = 2*time.Second, time.Second })

	t.Run("two simultaneous failures wake once naming both and the open third", func(t *testing.T) {
		heavyDir := fakeHeavy(t)
		for _, h := range []string{"301", "302", "303"} {
			writeFakeMarker(t, heavyDir, "held-"+h, "")
		}
		cwd := t.TempDir()
		parked := suspendedTurnWithHandles(t, cwd, []string{"301", "302", "303"}, nil, false)
		writeFakeMarker(t, heavyDir, "failed-301", "1\nfirst boom\n")
		writeFakeMarker(t, heavyDir, "failed-302", "2\nsecond boom\n")

		launcher := &finishingLauncher{}
		service := NewService(Options{Launcher: launcher, Executable: func() (string, error) { return "fake", nil }})
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		_, code, err := service.Follow(ctx, WaitRequest{JobID: parked.ID, CWD: cwd})
		if err != nil || code != WaitExitFinished || launcher.count() != 1 {
			t.Fatalf("code=%d count=%d err=%v", code, launcher.count(), err)
		}
		prompt, _ := jobs.NewStore(cwd).ReadPrompt(launcher.started[0].ID)
		for _, want := range []string{
			"heavy:301, heavy:302",
			"first boom",
			"second boom",
			"Still open: heavy:303",
			"peeragent park heavy:303",
		} {
			if !strings.Contains(prompt, want) {
				t.Fatalf("missing %q in prompt:\n%s", want, prompt)
			}
		}
	})

	t.Run("two sequential failures across re-parked turns wake once each", func(t *testing.T) {
		heavyDir := fakeHeavy(t)
		for _, h := range []string{"311", "312", "313"} {
			writeFakeMarker(t, heavyDir, "held-"+h, "")
		}
		cwd := t.TempDir()
		store := jobs.NewStore(cwd)
		parked := suspendedTurnWithHandles(t, cwd, []string{"311", "312", "313"}, nil, false)

		var mu sync.Mutex
		var started []jobs.Job
		var service *Service
		launcher := &callbackLauncher{launch: func(_ string, job jobs.Job) error {
			mu.Lock()
			started = append(started, job)
			turnNum := len(started)
			mu.Unlock()
			if turnNum == 1 {
				// Re-park on the remaining open handles 312 and 313, then fail 312.
				if _, err := service.Park(context.Background(), ParkRequest{Store: store, JobID: job.ID, Handles: []string{"312", "313"}}); err != nil {
					return err
				}
				if err := FinishJob(store, job, result.Result{Status: result.StatusSuccess, Summary: "reparked", Metadata: result.Metadata{AgentSession: job.Session()}}); err != nil {
					return err
				}
				writeFakeMarker(t, heavyDir, "failed-312", "1\nsecond sequential boom\n")
				return nil
			}
			if err := store.WriteReport(job.ID, jobs.TurnReport{Kind: "handoff", Text: "done after two wakes", At: time.Now()}); err != nil {
				return err
			}
			return FinishJob(store, job, result.Result{Status: result.StatusSuccess, Summary: "done", Metadata: result.Metadata{AgentSession: job.Session()}})
		}}
		service = NewService(Options{Launcher: launcher, Executable: func() (string, error) { return "fake", nil }})
		writeFakeMarker(t, heavyDir, "failed-311", "1\nfirst sequential boom\n")

		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		res, code, err := service.Follow(ctx, WaitRequest{JobID: parked.ID, CWD: cwd})
		if err != nil || code != WaitExitFinished || len(started) != 2 {
			t.Fatalf("code=%d started=%d err=%v", code, len(started), err)
		}
		p1, _ := store.ReadPrompt(started[0].ID)
		p2, _ := store.ReadPrompt(started[1].ID)
		if !strings.Contains(p1, "first sequential boom") || !strings.Contains(p1, "peeragent park heavy:312 heavy:313") {
			t.Fatalf("first resume prompt:\n%s", p1)
		}
		if !strings.Contains(p2, "second sequential boom") || !strings.Contains(p2, "peeragent park heavy:313") {
			t.Fatalf("second resume prompt:\n%s", p2)
		}
		if res.Metadata.JobID != started[1].ID {
			t.Fatalf("final job=%s want %s", res.Metadata.JobID, started[1].ID)
		}
	})
}

func TestFailureWhileFollowerRestartsWakesOnce(t *testing.T) {
	followInterval, claimerPollEvery = 20*time.Millisecond, 20*time.Millisecond
	t.Cleanup(func() { followInterval, claimerPollEvery = 2*time.Second, time.Second })

	heavyDir := fakeHeavy(t)
	for _, h := range []string{"401", "402"} {
		writeFakeMarker(t, heavyDir, "held-"+h, "")
	}
	cwd := t.TempDir()
	// Old parked turn (mode "all") inherits the fail-fast rule on the follower's next start.
	parked := suspendedTurnWithHandles(t, cwd, []string{"401", "402"}, nil, false)
	launcher := &finishingLauncher{}
	service := NewService(Options{Launcher: launcher, Executable: func() (string, error) { return "fake", nil }})

	// Follower 1 begins waiting, then stops (simulating restart) right as 401 fails.
	ctx1, cancel1 := context.WithCancel(t.Context())
	done1 := make(chan error, 1)
	go func() {
		_, _, err := service.Follow(ctx1, WaitRequest{JobID: parked.ID, CWD: cwd})
		done1 <- err
	}()
	time.Sleep(80 * time.Millisecond)
	cancel1()
	<-done1

	// Failure lands while no follower is running.
	writeFakeMarker(t, heavyDir, "failed-401", "1\nrestarted boom\n")

	// Follower 2 starts and wakes the turn once.
	ctx2, cancel2 := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel2()
	res2, code2, err := service.Follow(ctx2, WaitRequest{JobID: parked.ID, CWD: cwd})
	if err != nil || code2 != WaitExitFinished || launcher.count() != 1 {
		t.Fatalf("follower 2: code=%d count=%d err=%v", code2, launcher.count(), err)
	}
	// Follower 3 starting later follows the existing resume and never wakes a second time.
	res3, code3, err := service.Follow(ctx2, WaitRequest{JobID: parked.ID, CWD: cwd})
	if err != nil || code3 != WaitExitFinished || res3.Metadata.JobID != res2.Metadata.JobID || launcher.count() != 1 {
		t.Fatalf("follower 3: code=%d job=%s count=%d err=%v", code3, res3.Metadata.JobID, launcher.count(), err)
	}
	prompt, _ := jobs.NewStore(cwd).ReadPrompt(res2.Metadata.JobID)
	if !strings.Contains(prompt, "restarted boom") || !strings.Contains(prompt, "peeragent park heavy:402") {
		t.Fatalf("resume prompt:\n%s", prompt)
	}
}

func TestWaitFolderNeverAndHeavyFailureInMixedSet(t *testing.T) {
	followInterval, claimerPollEvery = 20*time.Millisecond, 20*time.Millisecond
	t.Cleanup(func() { followInterval, claimerPollEvery = 2*time.Second, time.Second })

	t.Run("wait folder never wakes while heavy job stays open", func(t *testing.T) {
		heavyDir := fakeHeavy(t)
		writeFakeMarker(t, heavyDir, "held-501", "")
		cwd := t.TempDir()
		wDir := filepath.Join(cwd, "w-never")
		writeWaitSpec(t, wDir, 1)

		parked := suspendedTurnWithHandles(t, cwd, []string{"501", "wait:" + wDir}, nil, false)
		launcher := &finishingLauncher{}
		service := NewService(Options{Launcher: launcher, Executable: func() (string, error) { return "fake", nil }})

		writeWaitResult(t, wDir, "1", "never", "main build failed")
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		_, code, err := service.Follow(ctx, WaitRequest{JobID: parked.ID, CWD: cwd})
		if err != nil || code != WaitExitFinished || launcher.count() != 1 {
			t.Fatalf("code=%d count=%d err=%v", code, launcher.count(), err)
		}
		prompt, _ := jobs.NewStore(cwd).ReadPrompt(launcher.started[0].ID)
		for _, want := range []string{
			"wait:" + wDir,
			"ended: never",
			"main build failed",
			"Still open: heavy:501",
			"peeragent park heavy:501",
		} {
			if !strings.Contains(prompt, want) {
				t.Fatalf("missing %q in prompt:\n%s", want, prompt)
			}
		}
	})

	t.Run("heavy failure wakes while wait folder stays open", func(t *testing.T) {
		heavyDir := fakeHeavy(t)
		writeFakeMarker(t, heavyDir, "held-502", "")
		cwd := t.TempDir()
		wDir := filepath.Join(cwd, "w-open")
		writeWaitSpec(t, wDir, 1)

		parked := suspendedTurnWithHandles(t, cwd, []string{"502", "wait:" + wDir}, nil, false)
		launcher := &finishingLauncher{}
		service := NewService(Options{Launcher: launcher, Executable: func() (string, error) { return "fake", nil }})

		writeFakeMarker(t, heavyDir, "failed-502", "1\ncompile error\n")
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		_, code, err := service.Follow(ctx, WaitRequest{JobID: parked.ID, CWD: cwd})
		if err != nil || code != WaitExitFinished || launcher.count() != 1 {
			t.Fatalf("code=%d count=%d err=%v", code, launcher.count(), err)
		}
		prompt, _ := jobs.NewStore(cwd).ReadPrompt(launcher.started[0].ID)
		for _, want := range []string{
			"heavy:502",
			"compile error",
			"wait " + wDir + " still waiting",
			"Still open: wait:" + wDir,
			"peeragent park wait:" + wDir,
		} {
			if !strings.Contains(prompt, want) {
				t.Fatalf("missing %q in prompt:\n%s", want, prompt)
			}
		}
	})
}

type callbackLauncher struct {
	launch func(string, jobs.Job) error
}

func (c *callbackLauncher) Launch(bin string, job jobs.Job) error {
	return c.launch(bin, job)
}
