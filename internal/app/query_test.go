package app

import (
	"context"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/nklisch/peeragent/internal/jobs"
	"github.com/nklisch/peeragent/internal/result"
)

type queryFixture struct {
	state, repo, worktree string
	running, lost, done   string
	busy                  string
}

func newQueryFixture(t *testing.T) queryFixture {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f := queryFixture{state: filepath.Join(root, "state"), repo: filepath.Join(root, "repo"), worktree: filepath.Join(root, "tree")}
	t.Setenv("PEERAGENT_STATE_DIR", f.state)
	for _, args := range [][]string{{"init", "--quiet", f.repo},
		{"-C", f.repo, "-c", "user.name=T", "-c", "user.email=t@example.invalid", "-c", "commit.gpgsign=false", "commit", "--quiet", "--allow-empty", "-m", "x"},
		{"-C", f.repo, "worktree", "add", "--quiet", "--detach", f.worktree}} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	dead := exec.Command("true")
	if err := dead.Run(); err != nil {
		t.Fatal(err)
	}
	make := func(cwd string, status jobs.Status, worker *jobs.ProcessIdentity, session string) string {
		t.Helper()
		store := jobs.NewStore(cwd)
		job, err := store.Create(cwd, jobs.ExecSpec{Agent: "codex", Model: "luna", Resume: session}, "task")
		if err != nil {
			t.Fatal(err)
		}
		job.Status, job.Worker = status, worker
		if err := store.Save(job); err != nil {
			t.Fatal(err)
		}
		if _, err := jobs.WriteIndexedJob(jobs.JobIndexEntry(job)); err != nil {
			t.Fatal(err)
		}
		if session != "" {
			if err := jobs.IndexSessionJob(session, job.ID, cwd); err != nil {
				t.Fatal(err)
			}
		}
		return job.ID
	}
	self := jobs.IdentifyProcess(os.Getpid())
	gone := jobs.ProcessIdentity{PID: dead.Process.Pid, BootID: self.BootID, StartTime: "1"}
	f.running = make(f.repo, jobs.StatusRunning, &self, "s1")
	f.lost = make(f.worktree, jobs.StatusRunning, &gone, "s1")
	f.done = make(f.repo, jobs.StatusComplete, nil, "s2")
	f.busy = make(f.repo, jobs.StatusComplete, nil, "")
	return f
}

type fileState map[string]string

// snapshotFiles records every file's size and modification time under dirs.
func snapshotFiles(t *testing.T, dirs ...string) fileState {
	t.Helper()
	out := fileState{}
	for _, dir := range dirs {
		_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return nil
			}
			info, err := d.Info()
			if err == nil {
				out[p] = info.ModTime().String() + "/" + string(rune(info.Size()))
			}
			return nil
		})
	}
	return out
}

func diffFiles(a, b fileState) []string {
	var out []string
	for p, v := range a {
		if b[p] != v {
			out = append(out, "changed or removed "+p)
		}
	}
	for p := range b {
		if _, ok := a[p]; !ok {
			out = append(out, "created "+p)
		}
	}
	sort.Strings(out)
	return out
}

func rowsByID(env QueryEnvelope) map[string]QueryRow {
	out := map[string]QueryRow{}
	for _, r := range env.Rows {
		out[r.JobID] = r
	}
	return out
}

// Every source of the scoped query writes nothing on clean state,
// takes no job lock (a held lock leaves the row busy rather than waiting),
// and reports each running worker's identity as checked now.
func TestScopedQueryIsReadOnlyAndChecksWorkers(t *testing.T) {
	f := newQueryFixture(t)
	svc := NewService(Options{})
	store := jobs.NewStore(f.repo)
	for _, q := range []JobQuery{
		{Repo: f.repo, Snapshot: true},
		{Repo: f.repo, Live: true, Active: true},
		{Repo: f.repo, Live: true},
		{Session: "s1", Checkouts: []string{f.repo}, Live: true},
	} {
		held, release, done := make(chan struct{}), make(chan struct{}), make(chan error)
		go func() {
			done <- store.WithJobLock(f.busy, func() error { close(held); <-release; return nil })
		}()
		<-held
		before := snapshotFiles(t, f.state, f.repo, f.worktree)
		start := time.Now()
		env, err := svc.QueryJobs(q)
		elapsed := time.Since(start)
		after := snapshotFiles(t, f.state, f.repo, f.worktree)
		close(release)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if err != nil {
			t.Fatalf("%+v: %v", q, err)
		}
		if changes := diffFiles(before, after); len(changes) > 0 {
			t.Fatalf("%s query wrote files: %v", env.Source, changes)
		}
		if elapsed > 3*time.Second {
			t.Fatalf("%s query waited on a held lock: %s", env.Source, elapsed)
		}
		rows := rowsByID(env)
		if r, ok := rows[f.running]; !ok || r.Worker != string(jobs.WorkerAlive) {
			t.Errorf("%s: running worker %+v", env.Source, r)
		}
		if q.Session == "" {
			if r, ok := rows[f.lost]; !ok || r.Worker != string(jobs.WorkerLost) {
				t.Errorf("%s: lost worker %+v", env.Source, r)
			}
		} else if _, ok := rows[f.lost]; ok {
			t.Errorf("session query left its checkouts: %+v", rows[f.lost])
		}
		if _, ok := rows[f.done]; q.Active && ok {
			t.Errorf("active query listed settled history")
		}
		if r, ok := rows[f.busy]; ok && !r.Busy {
			t.Errorf("%s: a held job read as settled: %+v", env.Source, r)
		}
		if !env.Coverage.Complete {
			t.Errorf("%s coverage incomplete: %+v", env.Source, env.Coverage)
		}
		if r := rows[f.running]; r.RecordDir == nil || filepath.Base(*r.RecordDir) != f.running {
			t.Errorf("physical row without record_dir: %+v", r)
		}
	}
}

// --repo spans the live linked worktree and, once removed, keeps its jobs
// through the recorded link; a plain checkout query stays on its own.
func TestRepoQueryKeepsRemovedCheckout(t *testing.T) {
	f := newQueryFixture(t)
	svc := NewService(Options{})
	if err := os.RemoveAll(f.worktree); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "-C", f.repo, "worktree", "prune").CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	env, err := svc.QueryJobs(JobQuery{Repo: f.repo, Live: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(env.Scope.RemovedCheckouts) != 1 || env.Scope.RemovedCheckouts[0] != f.worktree {
		t.Fatalf("removed checkouts %v", env.Scope.RemovedCheckouts)
	}
	if _, ok := rowsByID(env)[f.lost]; !ok {
		t.Fatalf("the removed checkout's job is missing")
	}
	only, err := svc.QueryJobs(JobQuery{Checkouts: []string{f.repo}, Live: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := rowsByID(only)[f.lost]; ok {
		t.Fatalf("an exact checkout query widened to a sibling")
	}
}

// The physical query's rows carry the fields the released listing gives.
func TestLiveQueryMatchesReleasedListing(t *testing.T) {
	f := newQueryFixture(t)
	svc := NewService(Options{})
	env, err := svc.QueryJobs(JobQuery{Checkouts: []string{f.repo}, Live: true})
	if err != nil {
		t.Fatal(err)
	}
	legacy, err := svc.ListJobs(context.Background(), f.repo, false)
	if err != nil {
		t.Fatal(err)
	}
	got := rowsByID(env)
	if len(got) != len(legacy) {
		t.Fatalf("query %d rows, listing %d", len(got), len(legacy))
	}
	for _, want := range legacy {
		row, ok := got[want.JobID]
		if !ok {
			t.Fatalf("missing %s", want.JobID)
		}
		have := row.JobStatus
		for name, pair := range map[string][2]string{
			"agent": {have.Agent, want.Agent}, "model": {have.Model, want.Model}, "session": {have.AgentSession, want.AgentSession},
			"cwd": {have.CWD, want.CWD}, "status": {string(have.Status), string(want.Status)}, "turn": {have.TurnEnd, want.TurnEnd},
			"started": {have.StartedAt.String(), want.StartedAt.String()},
		} {
			if pair[0] != pair[1] {
				t.Errorf("%s %s: query %q, listing %q", want.JobID, name, pair[0], pair[1])
			}
		}
	}
	if !strings.HasPrefix(CoverageLine(env), "peeragent: source physical") {
		t.Fatalf("coverage line %q", CoverageLine(env))
	}
}

// Settling 45 of 50 jobs through the dead-worker path drops them from
// index/running on the file protocol too, so list --live --active opens only
// the 5 live job folders.
func TestRunningIndexSettleDeadWorkersAndLiveActiveInspection(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(root, "state")
	cwd := filepath.Join(root, "repo")
	if err := os.MkdirAll(cwd, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PEERAGENT_STATE_DIR", state)

	dead := exec.Command("true")
	if err := dead.Run(); err != nil {
		t.Fatal(err)
	}
	self := jobs.IdentifyProcess(os.Getpid())
	gone := jobs.ProcessIdentity{PID: dead.Process.Pid, BootID: self.BootID, StartTime: "1"}

	store := jobs.NewStore(cwd)
	liveIDs := map[string]bool{}
	var deadJobs []jobs.Job
	for i := 0; i < 50; i++ {
		job, err := store.Create(cwd, jobs.ExecSpec{Agent: "codex", Model: "luna"}, "task")
		if err != nil {
			t.Fatal(err)
		}
		if i < 5 {
			w := self
			job.Worker = &w
			liveIDs[job.ID] = true
		} else {
			w := gone
			job.Worker = &w
			deadJobs = append(deadJobs, job)
		}
		if err := store.Save(job); err != nil {
			t.Fatal(err)
		}
		if _, err := jobs.WriteIndexedJob(jobs.JobIndexEntry(job)); err != nil {
			t.Fatal(err)
		}
	}

	// Settle all 45 dead-worker jobs through reconcileWorker.
	for _, job := range deadJobs {
		settled, err := reconcileWorker(store, job)
		if err != nil || settled.Status != jobs.StatusInterrupted {
			t.Fatalf("reconcile %s: status=%s err=%v", job.ID, settled.Status, err)
		}
	}

	running, err := jobs.RunningIndex()
	if err != nil {
		t.Fatal(err)
	}
	if len(running) != 5 {
		t.Fatalf("index/running holds %d entries, want 5", len(running))
	}
	for _, e := range running {
		if !liveIDs[e.ID] {
			t.Fatalf("settled job %s still in index/running", e.ID)
		}
	}

	env, err := NewService(Options{}).QueryJobs(JobQuery{Checkouts: []string{cwd}, Live: true, Active: true})
	if err != nil {
		t.Fatal(err)
	}
	if got := env.Coverage.Counts["inspected"]; got != 5 {
		t.Fatalf("list --live --active opened %d folders, want 5 (counts=%v)", got, env.Coverage.Counts)
	}
	if got := env.Coverage.Counts["settled_unopened"]; got != 45 {
		t.Fatalf("settled_unopened=%d, want 45", got)
	}
	if len(env.Rows) != 5 {
		t.Fatalf("active rows=%d, want 5", len(env.Rows))
	}
}

// A stale running row whose folder says complete (or whose folder is gone with
// a dead worker) leaves index/running after one live listing; a live worker
// stays.
func TestLiveListingWritesBackStaleRunningCandidates(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(root, "state")
	cwd := filepath.Join(root, "repo")
	if err := os.MkdirAll(cwd, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PEERAGENT_STATE_DIR", state)

	dead := exec.Command("true")
	if err := dead.Run(); err != nil {
		t.Fatal(err)
	}
	self := jobs.IdentifyProcess(os.Getpid())
	gone := jobs.ProcessIdentity{PID: dead.Process.Pid, BootID: self.BootID, StartTime: "1"}
	store := jobs.NewStore(cwd)

	live, err := store.Create(cwd, jobs.ExecSpec{Agent: "codex", Model: "luna"}, "live")
	if err != nil {
		t.Fatal(err)
	}
	live.Worker = &self
	if err := store.Save(live); err != nil {
		t.Fatal(err)
	}
	if _, err := jobs.WriteIndexedJob(jobs.JobIndexEntry(live)); err != nil {
		t.Fatal(err)
	}

	// Simulate a stale running index row whose folder is already complete.
	stale, err := store.Create(cwd, jobs.ExecSpec{Agent: "codex", Model: "luna"}, "stale")
	if err != nil {
		t.Fatal(err)
	}
	stale.Worker = &gone
	if err := store.Save(stale); err != nil {
		t.Fatal(err)
	}
	if _, err := jobs.WriteIndexedJob(jobs.JobIndexEntry(stale)); err != nil {
		t.Fatal(err)
	}
	stale.Status = jobs.StatusComplete
	if err := store.Save(stale); err != nil {
		t.Fatal(err)
	}

	// Simulate a stale running index row whose folder disappeared after worker death.
	vanished, err := store.Create(cwd, jobs.ExecSpec{Agent: "codex", Model: "luna"}, "gone")
	if err != nil {
		t.Fatal(err)
	}
	vanished.Worker = &gone
	if err := store.Save(vanished); err != nil {
		t.Fatal(err)
	}
	if _, err := jobs.WriteIndexedJob(jobs.JobIndexEntry(vanished)); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Dir(vanished.LogPath)); err != nil {
		t.Fatal(err)
	}

	env, err := NewService(Options{}).QueryJobs(JobQuery{Checkouts: []string{cwd}, Live: true, Active: true})
	if err != nil {
		t.Fatal(err)
	}
	rows := rowsByID(env)
	if _, ok := rows[live.ID]; !ok {
		t.Fatalf("live job missing from active listing: %+v", env.Rows)
	}
	if _, ok := rows[stale.ID]; ok {
		t.Fatalf("completed stale job appeared in active listing")
	}

	running, err := jobs.RunningIndex()
	if err != nil {
		t.Fatal(err)
	}
	if len(running) != 1 || running[0].ID != live.ID {
		t.Fatalf("index/running after one live listing = %+v, want only %s", running, live.ID)
	}
	entry, found, err := jobs.ReadIndexedJob(stale.ID)
	if err != nil || !found || entry.Status != jobs.StatusComplete {
		t.Fatalf("stale index/jobs entry = %+v found=%t err=%v, want complete", entry, found, err)
	}
	goneEntry, found, err := jobs.ReadIndexedJob(vanished.ID)
	if err != nil || !found || goneEntry.Status != jobs.StatusInterrupted {
		t.Fatalf("gone index/jobs entry = %+v found=%t err=%v, want interrupted", goneEntry, found, err)
	}
}

func TestSnapshotReusesOnlyUnchangedSettledJobs(t *testing.T) {
	f := newQueryFixture(t)
	service := NewService(Options{})
	query := func() QueryEnvelope {
		env, err := service.QueryJobs(JobQuery{Repo: f.repo, Snapshot: true})
		if err != nil || !env.Coverage.Complete {
			t.Fatalf("query: %v %+v", err, env.Coverage)
		}
		return env
	}
	store := jobs.NewStore(f.repo)
	if err := store.ClaimResume(f.busy, jobs.ResumeClaim{Turn: f.busy, Job: f.running}); err != nil {
		t.Fatal(err)
	}
	query()
	if got := query().Coverage.Counts["reused"]; got != 2 {
		t.Fatalf("want both finished jobs reused, got %d", got)
	}
	job, err := store.Load(f.done)
	if err != nil {
		t.Fatal(err)
	}
	job.Status = jobs.StatusFailed
	if err := store.Save(job); err != nil {
		t.Fatal(err)
	}
	changed := query()
	if got := changed.Coverage.Counts["reused"]; got != 1 {
		t.Fatalf("want one unchanged job, got %d", got)
	}
	for _, row := range changed.Rows {
		if row.JobID == f.done && row.Status == result.StatusFailed {
			return
		}
	}
	t.Fatal("updated result missing")
}
