package app

import (
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nklisch/peeragent/internal/jobs"
	"github.com/nklisch/peeragent/internal/result"
)

// A canceled parked turn never starts again: not by the follower waiting on
// it when its heavy job ends, nor by a later one. Its session stays usable.
func TestCancelClosesAParkedTurn(t *testing.T) {
	heavyDir := fakeHeavy(t)
	followInterval = 20 * time.Millisecond
	t.Cleanup(func() { followInterval = 2 * time.Second })
	launcher := &finishingLauncher{}
	service := NewService(Options{Launcher: launcher, Executable: func() (string, error) { return "fake", nil }})
	cwd := t.TempDir()
	parked := suspendedTurn(t, service, cwd)
	// From here heavy's wait lasts, as for a long build.
	if runtime.GOOS == "windows" {
		t.Skip("the waiting client is a shell script")
	}
	client := filepath.Join(heavyDir, "heavy")
	if err := os.Remove(client); err != nil { // the old one may still run
		t.Fatal(err)
	}
	if err := os.WriteFile(client, []byte("#!/bin/sh\nexec sleep 60\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	type end struct {
		res  result.Result
		code int
		err  error
	}
	follow := func() end {
		res, code, err := service.Follow(t.Context(), WaitRequest{JobID: parked.ID, CWD: cwd})
		return end{res, code, err}
	}
	waiting := make(chan end, 1)
	go func() { waiting <- follow() }()
	time.Sleep(100 * time.Millisecond)
	res, err := service.CancelJob(t.Context(), JobRequest{CWD: cwd, JobID: parked.ID, Reason: "given to another builder"})
	if err != nil || res.Status != result.StatusCancelled || !strings.Contains(res.Summary, "given to another builder") {
		t.Fatalf("cancel %s %s %v", res.Status, res.Summary, err)
	}
	for _, got := range []end{<-waiting, follow()} {
		if got.err != nil || got.code != WaitExitStopped || got.res.TurnEnd == nil || got.res.TurnEnd.Kind != jobs.TurnCanceled || got.res.TurnEnd.Reason != "given to another builder" {
			t.Fatalf("follower exit %d %v, end %#v", got.code, got.err, got.res.TurnEnd)
		}
	}
	statuses, err := service.JobStatuses(t.Context(), []JobRequest{{CWD: cwd, JobID: parked.ID}})
	if err != nil || statuses[0].Status != result.StatusCancelled {
		t.Fatalf("status %v %v", statuses, err)
	}
	if data, err := jobs.ReadArchivedResult(parked.ID); err != nil || !strings.Contains(string(data), `"cancelled"`) {
		t.Fatalf("archived result still says otherwise: %v", err)
	}
	open, err := service.OpenContinuations(t.Context())
	if err != nil || len(open) != 0 || launcher.count() != 0 {
		t.Fatalf("open %d, %d turns started, %v", len(open), launcher.count(), err)
	}
	// A follower of an older release reads only the claim: it is taken.
	if claim, err := jobs.NewStore(cwd).ReadResumeClaim(parked.ID); err != nil || claim == nil || claim.Failed == "" {
		t.Fatalf("claim %#v %v", claim, err)
	}
}

// chain parks and resumes a job twice and returns its three turns; the last is
// left as last says.
func chain(t *testing.T, cwd string, last jobs.Status) []jobs.Job {
	t.Helper()
	store := jobs.NewStore(cwd)
	first := suspendedTurn(t, nil, cwd)
	turns := []jobs.Job{first}
	for i := range 2 {
		prior := turns[len(turns)-1]
		job, err := store.Create(cwd, prior.Spec, "resume")
		if err != nil {
			t.Fatal(err)
		}
		job.AgentSession, job.ResumeOf = first.Session(), &jobs.JobRef{ID: prior.ID, CWD: cwd}
		if err := store.Save(job); err != nil {
			t.Fatal(err)
		}
		if err := store.ClaimResume(prior.ID, jobs.ResumeClaim{Session: first.Session(), Turn: prior.ID, Job: job.ID, CWD: cwd}); err != nil {
			t.Fatal(err)
		}
		if i == 0 || last == "parked" {
			if err := store.WriteWaitSet(job.ID, *first.TurnEnd.WaitSet); err != nil {
				t.Fatal(err)
			}
			if err := FinishJob(store, job, result.Result{Status: result.StatusSuccess, Summary: "parked", Metadata: result.Metadata{AgentSession: first.Session()}}); err != nil {
				t.Fatal(err)
			}
		} else if last == jobs.StatusComplete {
			if err := FinishJob(store, job, result.Result{Status: result.StatusSuccess, Summary: "done"}); err != nil {
				t.Fatal(err)
			}
		}
		if job, err = store.Load(job.ID); err != nil {
			t.Fatal(err)
		}
		turns = append(turns, job)
	}
	return turns
}

// The first id a launch printed reaches the newest turn, running, parked or ended.
func TestTheFirstIDReachesTheNewestTurn(t *testing.T) {
	for _, last := range []jobs.Status{jobs.StatusRunning, "parked", jobs.StatusComplete} {
		t.Run(string(last), func(t *testing.T) {
			fakeHeavy(t)
			cwd := t.TempDir()
			turns := chain(t, cwd, last)
			store, newest := jobs.NewStore(cwd), turns[2]
			service := NewService(Options{})
			receipt, err := service.TellWithReceipt(t.Context(), JobRequest{CWD: cwd, JobID: turns[0].ID}, "", "use the other branch")
			if err != nil || receipt.JobID != newest.ID || receipt.Asked != turns[0].ID {
				t.Fatalf("told %s (asked %s) %v, want %s", receipt.JobID, receipt.Asked, err, newest.ID)
			}
			for _, turn := range turns {
				box, err := store.Mailbox(turn.ID)
				if want := map[bool]int{true: 1}[turn.ID == newest.ID]; err != nil || len(box.Inbox) != want {
					t.Fatalf("turn %s holds %d messages, %v", turn.ID, len(box.Inbox), err)
				}
			}
			res, err := service.CancelJob(t.Context(), JobRequest{CWD: cwd, JobID: turns[0].ID, Reason: "given away"})
			if err != nil || res.Metadata.JobID != newest.ID || !strings.Contains(res.Metadata.LookupWarning, newest.ID) {
				t.Fatalf("canceled %s (%s) %v", res.Metadata.JobID, res.Metadata.LookupWarning, err)
			}
			ended := last == jobs.StatusComplete
			if (res.Status == result.StatusSuccess) != ended || strings.Contains(res.Metadata.LookupWarning, "nothing was canceled") != ended {
				t.Fatalf("status %s: %s", res.Status, res.Metadata.LookupWarning)
			}
			for _, turn := range turns[:2] {
				if now, err := store.Load(turn.ID); err != nil || now.Status != jobs.StatusComplete {
					t.Fatalf("an earlier turn changed: %s %v", now.Status, err)
				}
			}
		})
	}
}

// A message and a cancel raced against the follower's claim are never lost:
// the message is on the turn that runs or carried by it, and no turn starts
// after the cancel answered.
func TestTellAndCancelAgainstAClaim(t *testing.T) {
	fakeHeavy(t)
	claimerPollEvery, followInterval = 5*time.Millisecond, 5*time.Millisecond
	t.Cleanup(func() { claimerPollEvery, followInterval = time.Second, 2*time.Second })
	for i := range 12 {
		cwd := t.TempDir()
		launcher := &finishingLauncher{}
		service := NewService(Options{Launcher: launcher, Executable: func() (string, error) { return "fake", nil }})
		parked := suspendedTurn(t, service, cwd)
		followed := make(chan struct{})
		go func() {
			defer close(followed)
			_, _, _ = service.Follow(t.Context(), WaitRequest{JobID: parked.ID, CWD: cwd})
		}()
		time.Sleep(time.Duration(i*4) * time.Millisecond)
		req := JobRequest{CWD: cwd, JobID: parked.ID}
		receipt, err := service.TellWithReceipt(t.Context(), req, "", "one more thing")
		if err != nil {
			t.Fatal(err)
		}
		res, err := service.CancelJob(t.Context(), req)
		if err != nil {
			t.Fatal(err)
		}
		<-followed
		// The stand-in launcher starts what it is given; a real worker of a
		// canceled job is refused its registration and runs no agent.
		if canceled, err := jobs.NewStore(cwd).Load(res.Metadata.JobID); err != nil || (res.Status == result.StatusCancelled) != (canceled.Status == jobs.StatusCancelled) {
			t.Fatalf("canceled %s, now %s, %v", res.Status, canceled.Status, err)
		}
		if res.Status == result.StatusCancelled && res.Metadata.JobID == parked.ID && launcher.count() != 0 {
			t.Fatal("a turn started after the cancel answered")
		}
		if receipt.JobID == parked.ID && launcher.count() == 1 {
			carried := false
			for _, source := range launcher.started[0].InboxSources {
				carried = carried || source.JobID == parked.ID
			}
			if !carried {
				t.Fatal("the message stayed behind")
			}
		}
	}
}

// A second follower waits for as long as the first is busy resuming.
func TestASecondFollowerWaitsForTheFirst(t *testing.T) {
	fakeHeavy(t)
	claimerPollEvery, claimerPatience, followInterval = 10*time.Millisecond, 50*time.Millisecond, 10*time.Millisecond
	t.Cleanup(func() { claimerPollEvery, claimerPatience, followInterval = time.Second, 30*time.Second, 2*time.Second })
	cwd := t.TempDir()
	launcher := &finishingLauncher{}
	hold := make(chan struct{})
	first := NewService(Options{Launcher: launcher, Executable: func() (string, error) { <-hold; return "fake", nil }})
	parked := suspendedTurn(t, first, cwd)
	type end struct {
		id   string
		code int
		err  error
	}
	ends := make(chan end, 2)
	follow := func(s *Service) {
		res, code, err := s.Follow(t.Context(), WaitRequest{JobID: parked.ID, CWD: cwd})
		ends <- end{res.Metadata.JobID, code, err}
	}
	go follow(first)
	for {
		if claim, _ := jobs.NewStore(cwd).ReadResumeClaim(parked.ID); claim != nil {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	go follow(NewService(Options{Launcher: launcher}))
	time.Sleep(300 * time.Millisecond)
	select {
	case got := <-ends:
		t.Fatalf("gave up: %+v", got)
	default:
	}
	close(hold)
	a, b := <-ends, <-ends
	if a != b || a.code != WaitExitFinished || launcher.count() != 1 {
		t.Fatalf("%+v and %+v, %d turns", a, b, launcher.count())
	}
}

// A parked turn's row says who follows it; a dead follower does not count.
func TestAParkedTurnNamesItsFollowers(t *testing.T) {
	fakeHeavy(t)
	cwd := t.TempDir()
	service := NewService(Options{})
	parked := suspendedTurn(t, service, cwd)
	store := jobs.NewStore(cwd)
	followers := func() []jobs.Follower {
		t.Helper()
		rows, err := service.JobStatuses(t.Context(), []JobRequest{{CWD: cwd, JobID: parked.ID}})
		if err != nil || rows[0].Followers == nil || len(rows[0].WaitsOn) != 1 || rows[0].WaitsOn[0].Handle != "123" {
			t.Fatalf("row %+v %v", rows, err)
		}
		open, err := service.OpenContinuations(t.Context())
		if err != nil || len(open) != 1 || open[0].Followers == nil || len(*open[0].Followers) != len(*rows[0].Followers) {
			t.Fatalf("list --parked disagrees: %v", err)
		}
		return *rows[0].Followers
	}
	if got := followers(); len(got) != 0 {
		t.Fatalf("followers %+v", got)
	}
	leave, err := store.RecordFollower(parked.ID, "night shift")
	if err != nil {
		t.Fatal(err)
	}
	dead := `{"pid":` + strconv.Itoa(os.Getpid()) + `,"start_time":"1","session":"gone","since":"2026-01-01T00:00:00Z"}`
	if err := os.WriteFile(filepath.Join(filepath.Dir(parked.LogPath), "followers", "dead.json"), []byte(dead), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := followers(); len(got) != 1 || got[0].Session != "night shift" || got[0].PID != os.Getpid() {
		t.Fatalf("followers %+v", got)
	}
	leave()
	if got := followers(); len(got) != 0 {
		t.Fatalf("followers %+v", got)
	}
}
