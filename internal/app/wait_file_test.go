package app

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nklisch/peeragent/internal/executil"
	"github.com/nklisch/peeragent/internal/input"
	"github.com/nklisch/peeragent/internal/jobs"
	"github.com/nklisch/peeragent/internal/result"
)

func stubTestWaitService(t *testing.T, unit string, active func() (bool, string, error)) {
	t.Helper()
	prev := checkWaitService
	checkWaitService = func(ctx context.Context, name string) (bool, string, error) {
		if name == unit {
			return active()
		}
		return prev(ctx, name)
	}
	t.Cleanup(func() { checkWaitService = prev })
}

func writeWaitSpecWithWriter(t *testing.T, dir string, revision any, writer any) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	doc := map[string]any{"revision": revision, "step": "test step"}
	if writer != nil {
		doc["writer"] = writer
	}
	data, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if err := jobs.AtomicWriteFile(filepath.Join(dir, "wait.json"), append(data, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
}

func writeWaitSpec(t *testing.T, dir string, revision any) {
	t.Helper()
	const unit = "test-wait.timer"
	stubTestWaitService(t, unit, func() (bool, string, error) { return true, "active", nil })
	writeWaitSpecWithWriter(t, dir, revision, map[string]any{"kind": "service", "unit": unit})
}

func writeWaitResult(t *testing.T, dir, revision, state string, lines ...string) {
	t.Helper()
	revDir := filepath.Join(dir, revision)
	if err := os.MkdirAll(revDir, 0o755); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(map[string]any{"state": state, "lines": lines})
	if err != nil {
		t.Fatal(err)
	}
	if err := jobs.AtomicWriteFile(filepath.Join(revDir, "result"), append(data, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
}

func suspendedTurnWithHandles(t *testing.T, cwd string, handles []string, optional []string, first bool) jobs.Job {
	t.Helper()
	service := NewService(Options{Launcher: &fakeLauncher{}, Executable: func() (string, error) { return "fake", nil }})
	launched, err := service.Launch(context.Background(), normalizedDelegation(t, input.Delegation{
		Agent: "codex", Model: "astra", Effort: "high", CWD: cwd, TaskText: "build the thing", Returns: "handoff",
	}))
	if err != nil {
		t.Fatal(err)
	}
	store := jobs.NewStore(cwd)
	id := launched.Metadata.JobID
	if err := RecordJobProgress(store, id, executil.Progress{Event: "thread.started", AgentSession: "sess-" + id}); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Park(context.Background(), ParkRequest{
		Store: store, JobID: id, Handles: handles, Optional: optional, First: first,
	}); err != nil {
		t.Fatal(err)
	}
	job, err := store.Load(id)
	if err != nil {
		t.Fatal(err)
	}
	if err := FinishJob(store, job, result.Result{
		Status: result.StatusSuccess, Summary: "parked", Metadata: result.Metadata{AgentSession: job.Session()},
	}); err != nil {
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

func TestParseAndCheckWaitHandles(t *testing.T) {
	got, err := ParseRunnerHandle("wait:/tmp/waits/abc")
	if err != nil || got.Kind != RunnerWait || got.Handle != "/tmp/waits/abc" || got.Given != "wait:/tmp/waits/abc" {
		t.Fatalf("wait handle: %#v %v", got, err)
	}
	if _, err := ParseRunnerHandle("wait:"); err == nil {
		t.Fatal("empty wait: handle accepted")
	}

	// wait:FOLDER requires wait.json at park time and needs no heavy binary.
	t.Setenv("PATH", t.TempDir())
	t.Setenv("HEAVYD_DASHBOARD", "http://127.0.0.1:1")
	cwd := t.TempDir()
	missing := filepath.Join(cwd, "no-such-wait")
	if err := os.MkdirAll(missing, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := CheckHandles(t.Context(), cwd, []RunnerHandle{{Kind: RunnerWait, Handle: missing, Given: "wait:" + missing}}); err == nil {
		t.Fatal("park accepted wait folder without wait.json")
	}

	// Bad revision (traversal) is refused.
	badRev := filepath.Join(cwd, "bad-rev")
	writeWaitSpec(t, badRev, "../escape")
	if _, err := CheckHandles(t.Context(), cwd, []RunnerHandle{{Kind: RunnerWait, Handle: badRev, Given: "wait:" + badRev}}); err == nil {
		t.Fatal("park accepted path-traversal revision")
	}

	// Valid wait.json (integer or string revision) parks cleanly; withdrawn
	// result does not count as ended, settled result counts at once.
	w1 := filepath.Join(cwd, "w1")
	writeWaitSpec(t, w1, 1)
	writeWaitResult(t, w1, "1", "withdrawn", "retracted")
	w2 := filepath.Join(cwd, "w2")
	writeWaitSpec(t, w2, "2")
	writeWaitResult(t, w2, "2", "true", "answer/ok: yes")

	members, err := CheckHandles(t.Context(), cwd, []RunnerHandle{
		{Kind: RunnerWait, Handle: "w1", Given: "wait:w1"},
		{Kind: RunnerWait, Handle: w2, Given: "wait:" + w2},
	})
	if err != nil || len(members) != 2 {
		t.Fatalf("check wait handles: %#v %v", members, err)
	}
	if members[0].Handle != w1 || members[0].Ended || members[0].State != "withdrawn" {
		t.Fatalf("withdrawn member = %#v", members[0])
	}
	if members[1].Handle != w2 || !members[1].Ended || members[1].State != "true" {
		t.Fatalf("settled member = %#v", members[1])
	}
}

// Proof case 1 + control: a turn parked on a heavy job and a wait folder
// together stays parked while the answer is missing or withdrawn, and resumes
// once with both reasons and the later-message rule once both end.
func TestMixedHeavyAndWaitStaysParkedUntilBothSettle(t *testing.T) {
	heavyDir := fakeHeavy(t)
	if err := os.WriteFile(filepath.Join(heavyDir, "held-123"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	followInterval = 20 * time.Millisecond
	t.Cleanup(func() { followInterval = 2 * time.Second })

	cwd := t.TempDir()
	waitDir := filepath.Join(cwd, "waits", "w-mix")
	writeWaitSpec(t, waitDir, 1)
	parked := suspendedTurnWithHandles(t, cwd, []string{"#123", "wait:" + waitDir}, nil, false)

	launcher := &finishingLauncher{}
	service := NewService(Options{Launcher: launcher, Executable: func() (string, error) { return "fake", nil }})
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	done := make(chan struct {
		res  result.Result
		code int
		err  error
	}, 1)
	go func() {
		res, code, err := service.Follow(ctx, WaitRequest{JobID: parked.ID, CWD: cwd})
		done <- struct {
			res  result.Result
			code int
			err  error
		}{res, code, err}
	}()

	waitFor(t, func() bool { return len(jobs.FollowersIn(filepath.Dir(parked.LogPath))) > 0 })

	// Control: heavy job ends, answer is missing -> stays parked.
	if err := os.WriteFile(filepath.Join(heavyDir, "ended-123"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-done:
		t.Fatalf("resumed while wait result was missing: %+v", got)
	case <-time.After(250 * time.Millisecond):
	}
	if launcher.count() != 0 {
		t.Fatalf("launched %d turns while answer missing", launcher.count())
	}

	// Withdrawn result resumes nobody.
	writeWaitResult(t, waitDir, "1", "withdrawn", "old answer")
	select {
	case got := <-done:
		t.Fatalf("resumed on withdrawn result: %+v", got)
	case <-time.After(250 * time.Millisecond):
	}
	if launcher.count() != 0 {
		t.Fatalf("launched %d turns on withdrawn result", launcher.count())
	}

	// Settled result for revision 1 resumes once with both reasons.
	writeWaitResult(t, waitDir, "1", "true", "answer/orders: yes (abc123)", "main: holds abc123")
	got := <-done
	if got.err != nil || got.code != WaitExitFinished || launcher.count() != 1 {
		t.Fatalf("follow = %+v, launches = %d", got, launcher.count())
	}
	prompt, err := jobs.NewStore(cwd).ReadPrompt(got.res.Metadata.JobID)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"#123 ended: succeeded",
		"answer/orders: yes (abc123)",
		"main: holds abc123",
		"Where two messages disagree, the later one holds.",
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("resume prompt missing %q:\n%s", want, prompt)
		}
	}
}

// Proof case 2: changing the answer (bumping wait.json's revision or
// withdrawing the result) between reading the result and claiming the resume
// under the turn's lock leaves the turn parked and passes over the older result.
func TestAnswerChangedBetweenResultAndResumeStaysParked(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(t *testing.T, waitDir string)
		rev    string
	}{
		{
			name: "revision bumped leaves old result superseded",
			mutate: func(t *testing.T, waitDir string) {
				// Leave 1/result as "true" and advance wait.json to revision 2:
				// the older revision's result must be passed over under the lock.
				writeWaitSpec(t, waitDir, 2)
			},
			rev: "2",
		},
		{
			name: "result withdrawn before claim",
			mutate: func(t *testing.T, waitDir string) {
				writeWaitResult(t, waitDir, "1", "withdrawn", "changed mind")
				writeWaitSpec(t, waitDir, 2)
			},
			rev: "2",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HEAVYD_DASHBOARD", "http://127.0.0.1:1")
			followInterval = 20 * time.Millisecond
			t.Cleanup(func() { followInterval = 2 * time.Second })

			cwd := t.TempDir()
			waitDir := filepath.Join(cwd, "waits", "w-race")
			writeWaitSpec(t, waitDir, 1)
			parked := suspendedTurnWithHandles(t, cwd, []string{"wait:" + waitDir}, nil, false)
			store := jobs.NewStore(cwd)

			launcher := &finishingLauncher{}
			service := NewService(Options{Launcher: launcher, Executable: func() (string, error) { return "fake", nil }})
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			done := make(chan struct {
				res  result.Result
				code int
				err  error
			}, 1)
			go func() {
				res, code, err := service.Follow(ctx, WaitRequest{JobID: parked.ID, CWD: cwd})
				done <- struct {
					res  result.Result
					code int
					err  error
				}{res, code, err}
			}()

			jobDir := filepath.Dir(parked.LogPath)
			waitFor(t, func() bool { return len(jobs.FollowersIn(jobDir)) > 0 })

			// Hold the turn's lock so Follow reads 1/result, clears its follower
			// record, and blocks right at resumeTurn's WithJobLock.
			if err := store.WithJobLock(parked.ID, func() error {
				writeWaitResult(t, waitDir, "1", "true", "stale rev 1 answer")
				waitFor(t, func() bool { return len(jobs.FollowersIn(jobDir)) == 0 })
				tc.mutate(t, waitDir)
				return nil
			}); err != nil {
				t.Fatal(err)
			}

			// The follower must pass over rev 1, re-record itself as waiting,
			// and keep the turn parked.
			waitFor(t, func() bool { return len(jobs.FollowersIn(jobDir)) > 0 })
			select {
			case got := <-done:
				t.Fatalf("resumed despite change before claim: %+v", got)
			case <-time.After(250 * time.Millisecond):
			}
			if launcher.count() != 0 {
				t.Fatalf("started %d resumes after change", launcher.count())
			}

			// Settling revision 2 now wakes the turn once with revision 2's lines.
			writeWaitResult(t, waitDir, tc.rev, "true", "fresh rev 2 answer")
			got := <-done
			if got.err != nil || got.code != WaitExitFinished || launcher.count() != 1 {
				t.Fatalf("follow after rev 2 = %+v, launches = %d", got, launcher.count())
			}
			prompt, err := store.ReadPrompt(got.res.Metadata.JobID)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(prompt, "fresh rev 2 answer") || strings.Contains(prompt, "stale rev 1 answer") {
				t.Fatalf("unexpected resume prompt:\n%s", prompt)
			}
		})
	}
}

func TestWaitFirstWakesOnWaitWhileHeavyStillRuns(t *testing.T) {
	heavyDir := fakeHeavy(t)
	if err := os.WriteFile(filepath.Join(heavyDir, "held-123"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	followInterval = 20 * time.Millisecond
	t.Cleanup(func() { followInterval = 2 * time.Second })

	cwd := t.TempDir()
	waitDir := filepath.Join(cwd, "waits", "w-first")
	writeWaitSpec(t, waitDir, 1)
	parked := suspendedTurnWithHandles(t, cwd, []string{"#123", "wait:" + waitDir}, nil, true)

	launcher := &finishingLauncher{}
	service := NewService(Options{Launcher: launcher, Executable: func() (string, error) { return "fake", nil }})
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	go func() {
		time.Sleep(80 * time.Millisecond)
		writeWaitResult(t, waitDir, "1", "true", "answer won first")
	}()
	res, code, err := service.Follow(ctx, WaitRequest{JobID: parked.ID, CWD: cwd})
	if err != nil || code != WaitExitFinished || launcher.count() != 1 {
		t.Fatalf("first follow: %v exit %d launches %d", err, code, launcher.count())
	}
	prompt, _ := jobs.NewStore(cwd).ReadPrompt(res.Metadata.JobID)
	if !strings.Contains(prompt, "answer won first") {
		t.Fatalf("prompt missing wait line:\n%s", prompt)
	}
}

type fakeFollowerManager struct {
	mu      sync.Mutex
	started []jobs.Job
	active  map[string]bool
}

func (f *fakeFollowerManager) Start(_ string, job jobs.Job) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.active == nil {
		f.active = map[string]bool{}
	}
	unit := FollowerUnitName(job.ID)
	f.started = append(f.started, job)
	f.active[unit] = true
	return unit, nil
}

func (f *fakeFollowerManager) Active(_ context.Context, unit string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.active[unit]
}

func (f *fakeFollowerManager) setActive(unit string, active bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.active == nil {
		f.active = map[string]bool{}
	}
	f.active[unit] = active
}

func TestDeclaredReportStartsFollowerServiceAndWaitOnlyListens(t *testing.T) {
	t.Setenv("HEAVYD_DASHBOARD", "http://127.0.0.1:1")
	followInterval = 20 * time.Millisecond
	t.Cleanup(func() { followInterval = 2 * time.Second })

	cwd := t.TempDir()
	waitDir := filepath.Join(cwd, "waits", "w-svc")
	writeWaitSpec(t, waitDir, 1)

	fm := &fakeFollowerManager{}
	var launchCount atomic.Int32
	launcher := mailboxLauncher{start: func(job jobs.Job) error {
		n := launchCount.Add(1)
		store := jobs.NewStore(job.CWD)
		if n == 1 {
			// Turn 1: parks on waitDir and ends suspended.
			if err := RecordJobProgress(store, job.ID, executil.Progress{Event: "thread.started", AgentSession: "sess-svc"}); err != nil {
				return err
			}
			svc := NewService(Options{})
			if _, err := svc.Park(context.Background(), ParkRequest{Store: store, JobID: job.ID, Handles: []string{"wait:" + waitDir}}); err != nil {
				return err
			}
			cur, _ := store.Load(job.ID)
			return FinishJob(store, cur, result.Result{Status: result.StatusSuccess, Summary: "parked", Metadata: result.Metadata{AgentSession: "sess-svc"}})
		}
		// Turn 2: hands back report.
		if err := store.WriteReport(job.ID, jobs.TurnReport{Kind: "handoff", Text: "all done", At: time.Now()}); err != nil {
			return err
		}
		cur, _ := store.Load(job.ID)
		return FinishJob(store, cur, result.Result{Status: result.StatusSuccess, Summary: "done", Metadata: result.Metadata{AgentSession: "sess-svc"}})
	}}
	service := NewService(Options{
		Launcher:   launcher,
		Follower:   fm,
		Executable: func() (string, error) { return "fake", nil },
	})

	// Job without --returns starts no follower service.
	plain, err := service.Launch(t.Context(), normalizedDelegation(t, input.Delegation{
		Agent: "codex", Model: "astra", CWD: cwd, TaskText: "plain",
	}))
	if err != nil || plain.Metadata.FollowerUnit != "" || len(fm.started) != 0 {
		t.Fatalf("plain launch started follower: %+v started=%d err=%v", plain.Metadata, len(fm.started), err)
	}
	launchCount.Store(0)

	// Job with --returns starts a user service named for it.
	launched, err := service.Launch(t.Context(), normalizedDelegation(t, input.Delegation{
		Agent: "codex", Model: "astra", CWD: cwd, TaskText: "work", Returns: "handoff",
	}))
	if err != nil {
		t.Fatal(err)
	}
	wantUnit := FollowerUnitName(launched.Metadata.JobID)
	if launched.Metadata.FollowerUnit != wantUnit || len(fm.started) != 1 {
		t.Fatalf("follower unit = %q want %q, started = %d", launched.Metadata.FollowerUnit, wantUnit, len(fm.started))
	}
	store := jobs.NewStore(cwd)
	turn1, err := store.Load(launched.Metadata.JobID)
	if err != nil || turn1.FollowerUnit != wantUnit {
		t.Fatalf("persisted follower unit = %q err=%v", turn1.FollowerUnit, err)
	}
	t.Cleanup(func() { _ = jobs.CloseContinuation(turn1.ID) })

	// Start two `peeragent wait` listeners by hand while the service is active
	// (with no service goroutine running yet!). Even if the wait result
	// appears, listeners must NOT record themselves as followers and must NOT
	// resume the turn while the service is active.
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	results := make([]result.Result, 2)
	codes := make([]int, 2)
	for i := range results {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			res, code, err := service.Follow(ctx, WaitRequest{JobID: turn1.ID, CWD: cwd})
			if err != nil {
				t.Errorf("listener %d: %v", i, err)
			}
			results[i], codes[i] = res, code
		}(i)
	}

	writeWaitResult(t, waitDir, "1", "true", "ready now")
	time.Sleep(250 * time.Millisecond)
	if got := launchCount.Load(); got != 1 {
		t.Fatalf("listening peeragent wait resumed the turn while service was active (launches=%d)", got)
	}
	if followers := jobs.FollowersIn(filepath.Dir(turn1.LogPath)); len(followers) != 0 {
		t.Fatalf("listening peeragent wait wrote follower records: %+v", followers)
	}

	// Now run the service itself (ServiceUnit set): it resumes once, starts no
	// second service, carries FollowerUnit to Turn 2, and both listeners finish
	// with Turn 2's report.
	svcRes, svcCode, svcErr := service.Follow(ctx, WaitRequest{JobID: turn1.ID, CWD: cwd, ServiceUnit: wantUnit})
	fm.setActive(wantUnit, false)
	if svcErr != nil || svcCode != WaitExitFinished {
		t.Fatalf("service follow: %v exit %d", svcErr, svcCode)
	}
	wg.Wait()
	if got := launchCount.Load(); got != 2 {
		t.Fatalf("total launches = %d, want 2 (turn 1 + one resume)", got)
	}
	if len(fm.started) != 1 {
		t.Fatalf("resume started a second follower service: %d", len(fm.started))
	}
	turn2, err := store.Load(svcRes.Metadata.JobID)
	if err != nil || turn2.FollowerUnit != wantUnit {
		t.Fatalf("turn 2 follower unit = %q, want %q (err=%v)", turn2.FollowerUnit, wantUnit, err)
	}
	for i, res := range results {
		if codes[i] != WaitExitFinished || res.Metadata.JobID != turn2.ID || res.TurnEnd == nil || res.TurnEnd.Report == nil || res.TurnEnd.Report.Text != "all done" {
			t.Fatalf("listener %d got %+v exit %d", i, res.TurnEnd, codes[i])
		}
	}
}

func TestSayToDeliversToExistingAgentMailboxAndHintsOtherwise(t *testing.T) {
	t.Setenv("PEERAGENT_STATE_DIR", t.TempDir())
	service := NewService(Options{})

	// Absent mailbox: queued with hint naming peeragent tell --as.
	receipt, err := service.SayAs(t.Context(), "crew-lead", "makers-production-lead", "hello before read")
	if err != nil || receipt.Status != "queued" || !strings.Contains(receipt.Reason, "peeragent tell --as makers-production-lead") {
		t.Fatalf("absent mailbox receipt = %+v err=%v", receipt, err)
	}

	// Once somebody has read or written the mailbox, say --to delivers there
	// from both standalone (--as) and peer job callers.
	if err := jobs.TouchAgentMailbox("makers-production-lead"); err != nil {
		t.Fatal(err)
	}
	receipt, err = service.SayAs(t.Context(), "crew-lead", "makers-production-lead", "ready for review")
	if err != nil || receipt.Status != "sent" || !strings.Contains(receipt.Reason, "inbox --as makers-production-lead") {
		t.Fatalf("standalone say --to mailbox = %+v err=%v", receipt, err)
	}

	cwd := t.TempDir()
	job, err := jobs.NewStore(cwd).Create(cwd, jobs.ExecSpec{Agent: "codex", Model: "astra"}, "work")
	if err != nil {
		t.Fatal(err)
	}
	receipt, err = service.SayTo(t.Context(), JobRequest{CWD: cwd, JobID: job.ID}, "makers-production-lead", "from peer job")
	if err != nil || receipt.Status != "sent" {
		t.Fatalf("peer say --to mailbox = %+v err=%v", receipt, err)
	}

	var got []jobs.Message
	if err := jobs.ReadAgentInbox("makers-production-lead", func(entries []jobs.Message) error {
		got = append(got, entries...)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || !strings.Contains(got[0].Text, "ready for review") || !strings.Contains(got[1].Text, "from peer job") {
		t.Fatalf("mailbox entries = %+v", got)
	}
}

func TestWaitClaimUsesCurrentResults(t *testing.T) {
	for _, change := range []string{"replace", "optional", "prune", "withdraw", "partial"} {
		t.Run(change, func(t *testing.T) {
			cwd := t.TempDir()
			dir := filepath.Join(cwd, "answer")
			handles := []string{"wait:" + dir}
			var optional []string
			if change == "optional" {
				other := filepath.Join(cwd, "required")
				writeWaitSpec(t, other, 1)
				writeWaitResult(t, other, "1", "true", "ready")
				optional, handles = handles, []string{"wait:" + other}
			}
			writeWaitSpec(t, dir, 1)
			writeWaitResult(t, dir, "1", "true", "old answer")
			parked := suspendedTurnWithHandles(t, cwd, handles, optional, false)
			store := jobs.NewStore(cwd)
			waiter := heavyWaiter{dir: cwd}
			outcome := waiter.waitMembersWithOutcome(t.Context(), *parked.TurnEnd.WaitSet)
			switch change {
			case "replace":
				writeWaitResult(t, dir, "1", "true", "new answer")
			case "optional":
				writeWaitResult(t, dir, "1", "withdrawn")
			case "prune":
				if err := os.RemoveAll(dir); err != nil {
					t.Fatal(err)
				}
			case "withdraw":
				writeWaitResult(t, dir, "1", "withdrawn")
			case "partial":
				if err := os.WriteFile(filepath.Join(dir, "1", "result"), []byte(`{"state":"true",`), 0600); err != nil {
					t.Fatal(err)
				}
			}
			launcher := &finishingLauncher{}
			service := NewService(Options{Launcher: launcher})
			_, err := service.resumeTurnWithOutcome(t.Context(), store, parked, parked.Session(), cwd, false, "stale", outcome)
			if !errors.Is(err, errWaitResultChanged) || launcher.count() != 0 {
				t.Fatalf("stale answer started %d jobs, err %v", launcher.count(), err)
			}
			if change == "prune" {
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()
				_, code, err := service.Follow(ctx, WaitRequest{CWD: cwd, JobID: parked.ID})
				if code != WaitExitFinished || err != nil || launcher.count() != 1 {
					t.Fatalf("a turn whose wait is gone was not woken once: exit %d, %v, %d starts", code, err, launcher.count())
				}
			}
		})
	}
}

func TestRecoveryDoesNotEraseCancellation(t *testing.T) {
	cwd := t.TempDir()
	writeWaitSpec(t, cwd, 1)
	writeWaitResult(t, cwd, "1", "true", "ready")
	parked := suspendedTurnWithHandles(t, cwd, []string{"wait:" + cwd}, nil, false)
	launcher := &finishingLauncher{}
	s := NewService(Options{Launcher: launcher})
	store := jobs.NewStore(cwd)
	id, err := jobs.NewJobID()
	if err != nil {
		t.Fatal(err)
	}
	claim := jobs.ResumeClaim{Session: parked.Session(), Turn: parked.ID, Job: id, CWD: cwd}
	if err := store.ClaimResume(parked.ID, claim); err != nil {
		t.Fatal(err)
	}
	req := JobRequest{CWD: cwd, JobID: parked.ID}
	if _, err := s.CancelJob(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	// An earlier reader reaches recovery only after cancel has answered.
	if _, err := s.followClaim(t.Context(), store, parked, claim, func(string) {}); err != nil {
		t.Fatal(err)
	}
	if got, err := store.ReadResumeClaim(parked.ID); err != nil || got == nil || got.Failed == "" {
		t.Fatalf("lost cancellation: %+v, %v", got, err)
	}
}

func TestFollowerKeepsArchivedResume(t *testing.T) {
	cwd := t.TempDir()
	writeWaitSpec(t, cwd, 1)
	writeWaitResult(t, cwd, "1", "true", "ready")
	parked := suspendedTurnWithHandles(t, cwd, []string{"wait:" + cwd}, nil, false)
	launcher := &finishingLauncher{}
	s := NewService(Options{Launcher: launcher})
	req := WaitRequest{CWD: cwd, JobID: parked.ID}
	first, code, err := s.Follow(t.Context(), req)
	if err != nil || code != 0 {
		t.Fatalf("first: %v %d", err, code)
	}
	if err := os.RemoveAll(filepath.Dir(launcher.started[0].LogPath)); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	again, code, err := s.Follow(ctx, req)
	if err != nil || code != 0 || again.Metadata.JobID != first.Metadata.JobID || launcher.count() != 1 {
		t.Fatalf("archived turn lost: %v %d %s, %d launches", err, code, again.Metadata.JobID, launcher.count())
	}
}

func TestStatusReportsOnlyStartedResumes(t *testing.T) {
	cwd := t.TempDir()
	writeWaitSpec(t, cwd, 1)
	parked := suspendedTurnWithHandles(t, cwd, []string{"wait:" + cwd}, nil, false)
	store := jobs.NewStore(cwd)
	id, err := jobs.NewJobID()
	if err != nil {
		t.Fatal(err)
	}
	req := JobRequest{CWD: cwd, JobID: parked.ID}
	s := NewService(Options{})
	for _, failure := range []string{"", "refused"} {
		if err := store.ReplaceResumeClaim(parked.ID, jobs.ResumeClaim{Session: parked.Session(), Turn: parked.ID, Job: id, CWD: cwd, Failed: failure}); err != nil {
			t.Fatal(err)
		}
		row, err := s.JobRecord(t.Context(), req)
		if err != nil || row.Followers == nil {
			t.Errorf("unstarted resume hid parked turn: %v", err)
		}
		rows, err := s.JobStatuses(t.Context(), []JobRequest{req})
		if err != nil || len(rows) != 1 || rows[0].ResumedBy != "" || rows[0].Followers == nil {
			t.Errorf("unstarted resume counted as picked up: %v %v", rows, err)
		}
	}
}

func TestParkRefusesWaitFolderWithoutLiveOutsideWriter(t *testing.T) {
	cwd := t.TempDir()

	// 1. Missing writer is refused with guidance on the ways that work.
	noWriter := filepath.Join(cwd, "no-writer")
	writeWaitSpecWithWriter(t, noWriter, 1, nil)
	_, err := checkHandlesForScope(t.Context(), cwd, []RunnerHandle{{Kind: RunnerWait, Handle: noWriter, Given: "wait:" + noWriter}}, "peeragent-worker-self.scope", 0, true)
	if err == nil || !strings.Contains(err.Error(), "no declared writer") || !strings.Contains(err.Error(), "heavy --detach") {
		t.Fatalf("expected refusal naming missing writer and heavy --detach, got %v", err)
	}

	// A folder of a wait tool that names its holder but no writer yet is accepted.
	byTool := filepath.Join(cwd, "by-tool")
	if err := os.MkdirAll(byTool, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(byTool, "wait.json"), []byte(`{"revision":1,"holder":{"agent":"builder"}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	held, err := checkHandlesForScope(t.Context(), cwd, []RunnerHandle{{Kind: RunnerWait, Handle: byTool, Given: "wait:" + byTool}}, "peeragent-worker-self.scope", 0, true)
	if err != nil || len(held) != 1 || held[0].Ended {
		t.Fatalf("expected a wait tool's folder to pass, got %#v %v", held, err)
	}

	// Already-settled wait without a live writer is allowed (already filled).
	settled := filepath.Join(cwd, "settled")
	writeWaitSpecWithWriter(t, settled, 1, nil)
	writeWaitResult(t, settled, "1", "true", "already done")
	members, err := checkHandlesForScope(t.Context(), cwd, []RunnerHandle{{Kind: RunnerWait, Handle: settled, Given: "wait:" + settled}}, "peeragent-worker-self.scope", 0, true)
	if err != nil || len(members) != 1 || !members[0].Ended {
		t.Fatalf("expected already-settled wait to pass, got %#v %v", members, err)
	}

	// 2. Inactive service writer is refused.
	inactiveSvc := filepath.Join(cwd, "inactive-svc")
	stubTestWaitService(t, "stopped.timer", func() (bool, string, error) { return false, "inactive", nil })
	writeWaitSpecWithWriter(t, inactiveSvc, 1, map[string]any{"kind": "service", "unit": "stopped.timer"})
	if _, err := checkHandlesForScope(t.Context(), cwd, []RunnerHandle{{Kind: RunnerWait, Handle: inactiveSvc, Given: "wait:" + inactiveSvc}}, "", 0, true); err == nil || !strings.Contains(err.Error(), "inactive") {
		t.Fatalf("expected inactive service refusal, got %v", err)
	}

	// 3. Dead process writer is refused.
	deadCmd := exec.Command("true")
	if err := deadCmd.Run(); err != nil {
		t.Fatal(err)
	}
	deadProc := filepath.Join(cwd, "dead-proc")
	writeWaitSpecWithWriter(t, deadProc, 1, map[string]any{"kind": "process", "pid": deadCmd.Process.Pid})
	if _, err := checkHandlesForScope(t.Context(), cwd, []RunnerHandle{{Kind: RunnerWait, Handle: deadProc, Given: "wait:" + deadProc}}, "", 0, true); err == nil || !strings.Contains(err.Error(), "already gone") {
		t.Fatalf("expected dead process refusal, got %v", err)
	}

	// 4. Live process inside the parking turn's own scope is refused.
	cmd := exec.Command("sleep", "60")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	prevScope := scopeUnitForPID
	scopeUnitForPID = func(pid int) string {
		if pid == cmd.Process.Pid {
			return "peeragent-worker-self.scope"
		}
		return prevScope(pid)
	}
	t.Cleanup(func() { scopeUnitForPID = prevScope })
	sameScope := filepath.Join(cwd, "same-scope")
	writeWaitSpecWithWriter(t, sameScope, 1, map[string]any{"kind": "process", "pid": cmd.Process.Pid})
	if _, err := checkHandlesForScope(t.Context(), cwd, []RunnerHandle{{Kind: RunnerWait, Handle: sameScope, Given: "wait:" + sameScope}}, "peeragent-worker-self.scope", 0, true); err == nil || !strings.Contains(err.Error(), "this turn's own scope") {
		t.Fatalf("expected same-scope refusal, got %v", err)
	}

	// 5. Live process descending from the turn's worker PID is refused.
	if _, err := checkHandlesForScope(t.Context(), cwd, []RunnerHandle{{Kind: RunnerWait, Handle: sameScope, Given: "wait:" + sameScope}}, "", os.Getpid(), true); err == nil || !strings.Contains(err.Error(), "belongs to this turn") {
		t.Fatalf("expected worker-descendant refusal, got %v", err)
	}

	// 6. Ended heavy writer is refused when no result was written.
	heavyDir := fakeHeavy(t)
	if err := os.WriteFile(filepath.Join(heavyDir, "ended-999"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	endedHeavy := filepath.Join(cwd, "ended-heavy")
	writeWaitSpecWithWriter(t, endedHeavy, 1, map[string]any{"kind": "heavy", "handle": "999"})
	if _, err := checkHandlesForScope(t.Context(), cwd, []RunnerHandle{{Kind: RunnerWait, Handle: endedHeavy, Given: "wait:" + endedHeavy}}, "", 0, true); err == nil || !strings.Contains(err.Error(), "already ended") {
		t.Fatalf("expected ended heavy writer refusal, got %v", err)
	}
}

func TestParkedTurnWakesAtOnceWhenWaitWriterDies(t *testing.T) {
	followInterval = 20 * time.Millisecond
	t.Cleanup(func() { followInterval = 2 * time.Second })

	cwd := t.TempDir()
	cmd := exec.Command("sleep", "60")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(exited)
	}()
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		<-exited
	})

	waitDir := filepath.Join(cwd, "waits", "proc-writer")
	writeWaitSpecWithWriter(t, waitDir, 1, map[string]any{"kind": "process", "pid": cmd.Process.Pid})
	prevScope := scopeUnitForPID
	scopeUnitForPID = func(pid int) string {
		if pid == cmd.Process.Pid {
			return "outside-writer.service"
		}
		return prevScope(pid)
	}
	t.Cleanup(func() { scopeUnitForPID = prevScope })
	parked := suspendedTurnWithHandles(t, cwd, []string{"wait:" + waitDir}, nil, false)

	launcher := &finishingLauncher{}
	service := NewService(Options{Launcher: launcher, Executable: func() (string, error) { return "fake", nil }})
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	done := make(chan struct {
		res  result.Result
		code int
		err  error
	}, 1)
	go func() {
		res, code, err := service.Follow(ctx, WaitRequest{JobID: parked.ID, CWD: cwd})
		done <- struct {
			res  result.Result
			code int
			err  error
		}{res, code, err}
	}()

	waitFor(t, func() bool { return len(jobs.FollowersIn(filepath.Dir(parked.LogPath))) > 0 })
	select {
	case got := <-done:
		t.Fatalf("woke while writer process was still alive: %+v", got)
	case <-time.After(150 * time.Millisecond):
	}

	// Kill the outside writer without writing a result: turn must wake at once.
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	<-exited

	select {
	case got := <-done:
		if got.err != nil || got.code != WaitExitFinished || launcher.count() != 1 {
			t.Fatalf("expected immediate wake on dead writer, got %+v launches=%d", got, launcher.count())
		}
		prompt, err := jobs.NewStore(cwd).ReadPrompt(got.res.Metadata.JobID)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(prompt, "will never settle") || !strings.Contains(prompt, "writer process") {
			t.Fatalf("resume prompt missing writer-gone reason:\n%s", prompt)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("parked turn did not wake when its wait folder's writer process died")
	}
}

func TestParkedTurnWakesAtOnceWhenWaitServiceStops(t *testing.T) {
	followInterval = 20 * time.Millisecond
	prevInterval := writerCheckInterval
	writerCheckInterval = 20 * time.Millisecond
	t.Cleanup(func() {
		followInterval = 2 * time.Second
		writerCheckInterval = prevInterval
	})

	var active atomic.Bool
	active.Store(true)
	stubTestWaitService(t, "vanishing.timer", func() (bool, string, error) {
		if active.Load() {
			return true, "active", nil
		}
		return false, "inactive", nil
	})

	cwd := t.TempDir()
	waitDir := filepath.Join(cwd, "waits", "svc-writer")
	writeWaitSpecWithWriter(t, waitDir, 1, map[string]any{"kind": "service", "unit": "vanishing.timer"})
	parked := suspendedTurnWithHandles(t, cwd, []string{"wait:" + waitDir}, nil, false)

	launcher := &finishingLauncher{}
	service := NewService(Options{Launcher: launcher, Executable: func() (string, error) { return "fake", nil }})
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	done := make(chan result.Result, 1)
	go func() {
		res, _, _ := service.Follow(ctx, WaitRequest{JobID: parked.ID, CWD: cwd})
		done <- res
	}()

	waitFor(t, func() bool { return len(jobs.FollowersIn(filepath.Dir(parked.LogPath))) > 0 })
	active.Store(false)

	select {
	case res := <-done:
		prompt, err := jobs.NewStore(cwd).ReadPrompt(res.Metadata.JobID)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(prompt, "will never settle") || !strings.Contains(prompt, "vanishing.timer") {
			t.Fatalf("resume prompt missing stopped service reason:\n%s", prompt)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("parked turn did not wake when its wait folder's writer service stopped")
	}
}
