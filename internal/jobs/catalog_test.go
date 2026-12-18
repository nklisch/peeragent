package jobs

import (
	"database/sql"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"
)

// catalogFixture is an isolated state root with a repository, a linked
// worktree that is later removed, a folder outside Git and jobs in each,
// written through the file protocol exactly as the released binary writes.
type catalogFixture struct {
	root, state, repo, worktree, plain string
	ids                                map[string]string
}

func newCatalogFixture(t *testing.T) catalogFixture {
	t.Helper()
	t.Cleanup(func() { closeCatalogHandles(); closeReadHandles() })
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f := catalogFixture{root: root, state: filepath.Join(root, "state"), repo: filepath.Join(root, "repo"),
		worktree: filepath.Join(root, "worktree"), plain: filepath.Join(root, "plain"), ids: map[string]string{}}
	t.Setenv("PEERAGENT_STATE_DIR", f.state)
	t.Setenv("PEERAGENT_JOB_RETENTION", "")
	git := func(args ...string) {
		t.Helper()
		out, err := exec.Command("git", args...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	git("init", "--quiet", f.repo)
	git("-C", f.repo, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "-c", "commit.gpgsign=false", "commit", "--quiet", "--allow-empty", "-m", "fixture")
	git("-C", f.repo, "worktree", "add", "--quiet", "--detach", f.worktree)
	if err := os.Mkdir(f.plain, 0o755); err != nil {
		t.Fatal(err)
	}
	create := func(name, cwd string, status Status, session string) {
		t.Helper()
		job, err := NewStore(cwd).Create(cwd, ExecSpec{Agent: "codex", Model: "luna", Resume: session}, "prompt for "+name)
		if err != nil {
			t.Fatal(err)
		}
		job.Status = status
		if status == StatusRunning {
			id := IdentifyProcess(os.Getpid())
			job.Worker = &id
		}
		if err := NewStore(cwd).Save(job); err != nil {
			t.Fatal(err)
		}
		entry := JobIndexEntry(job)
		entry.Summary = "summary of " + name
		if _, err := WriteIndexedJob(entry); err != nil {
			t.Fatal(err)
		}
		if session != "" {
			if err := IndexSessionJob(session, job.ID, cwd); err != nil {
				t.Fatal(err)
			}
			if err := IndexSession("codex", session, cwd); err != nil {
				t.Fatal(err)
			}
		}
		f.ids[name] = job.ID
		time.Sleep(1100 * time.Millisecond / 10)
	}
	create("main-done", f.repo, StatusComplete, "s-main")
	create("main-running", f.repo, StatusRunning, "")
	create("tree-done", f.worktree, StatusComplete, "s-tree")
	create("plain-failed", f.plain, StatusFailed, "")
	if err := OpenContinuation(f.ids["main-done"], f.repo); err != nil {
		t.Fatal(err)
	}
	if err := ArchiveResult(f.ids["tree-done"], []byte(`{"status":"success","summary":"archived","metadata":{"job_id":"`+f.ids["tree-done"]+`","cwd":"`+f.worktree+`"}}`)); err != nil {
		t.Fatal(err)
	}
	return f
}

type parityView struct {
	lookups  map[string]string
	indexed  map[string]IndexedJob
	running  []string
	parked   []string
	sessions map[string][]string
	all      []string
	removed  []string
}

func viewOf(t *testing.T, f catalogFixture) parityView {
	t.Helper()
	v := parityView{lookups: map[string]string{}, indexed: map[string]IndexedJob{}, sessions: map[string][]string{}}
	for _, id := range f.ids {
		cwd, err := LookupJob(id)
		if err != nil {
			t.Fatal(err)
		}
		v.lookups[id] = cwd
		e, found, err := ReadIndexedJob(id)
		if err != nil || !found {
			t.Fatalf("read %s: %v %v", id, found, err)
		}
		e.Worker = nil
		e.FinishedAt = nil
		v.indexed[id] = e
	}
	running, err := RunningIndex()
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range running {
		v.running = append(v.running, e.ID)
	}
	parked, err := OpenContinuations()
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range parked {
		v.parked = append(v.parked, r.ID)
	}
	for _, s := range []string{"s-main", "s-tree"} {
		refs, _, err := SessionIndex(s)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range refs {
			v.sessions[s] = append(v.sessions[s], r.ID+"@"+r.CWD)
		}
	}
	all, err := IndexedJobs()
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range all {
		v.all = append(v.all, e.ID)
	}
	sort.Strings(v.all)
	sort.Strings(v.running)
	v.removed, err = NewStore(f.repo).RemovedWorktrees()
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func activate(t *testing.T) ActivationReport {
	t.Helper()
	rep, err := Activate(ActivateOptions{Window: time.Minute, AssumeNoOlderWriters: "isolated test root"})
	if err != nil {
		t.Fatalf("activate: %v %+v", err, rep)
	}
	return rep
}

// The released file protocol stays exactly as it was until activation: no
// catalog appears, the legacy index files are written as before.
func TestFileProtocolWritesNoCatalog(t *testing.T) {
	f := newCatalogFixture(t)
	sel, err := CurrentSelection()
	if err != nil || sel.Protocol != ProtocolFile {
		t.Fatalf("selection %+v %v", sel, err)
	}
	if _, err := os.Stat(filepath.Join(f.state, "index", catalogFile)); !os.IsNotExist(err) {
		t.Fatalf("a file-protocol root grew a catalog: %v", err)
	}
	for _, rel := range []string{"index/jobs", "index/running", "index/parked", "index/sessions", "index/session-jobs"} {
		if _, err := os.Stat(filepath.Join(f.state, rel)); err != nil {
			t.Fatalf("legacy index %s missing: %v", rel, err)
		}
	}
}

// Activation imports the legacy sources, and every lookup the binary serves
// answers the same afterwards. New writes go to the catalog only.
func TestActivationKeepsFieldAndScopeParity(t *testing.T) {
	f := newCatalogFixture(t)
	if err := os.RemoveAll(f.worktree); err != nil {
		t.Fatal(err)
	}
	before := viewOf(t, f)
	rep := activate(t)
	if rep.Outcome != "selected" || rep.Compare == nil || !rep.Compare.Match() {
		t.Fatalf("activation %+v", rep)
	}
	after := viewOf(t, f)
	for id, cwd := range before.lookups {
		if after.lookups[id] != cwd {
			t.Errorf("lookup %s: %q became %q", id, cwd, after.lookups[id])
		}
		b, a := before.indexed[id], after.indexed[id]
		if b != a {
			t.Errorf("indexed %s:\n before %+v\n after  %+v", id, b, a)
		}
	}
	for name, pair := range map[string][2][]string{"running": {before.running, after.running}, "parked": {before.parked, after.parked},
		"all": {before.all, after.all}, "removed": {before.removed, after.removed},
		"s-main": {before.sessions["s-main"], after.sessions["s-main"]}, "s-tree": {before.sessions["s-tree"], after.sessions["s-tree"]}} {
		if strings.Join(pair[0], ",") != strings.Join(pair[1], ",") {
			t.Errorf("%s: %v became %v", name, pair[0], pair[1])
		}
	}
	if len(after.removed) != 1 || after.removed[0] != f.worktree {
		t.Errorf("removed worktree not kept in the repository's scope: %v", after.removed)
	}
	if dir, err := sessionAlias("codex", "s-main"); err != nil || dir != f.repo {
		t.Errorf("session alias: %q %v", dir, err)
	}
	// New writes go to the catalog and never recreate a retired index.
	job, err := NewStore(f.plain).Create(f.plain, ExecSpec{Agent: "claude"}, "after")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := WriteIndexedJob(JobIndexEntry(job)); err != nil {
		t.Fatal(err)
	}
	if cwd, err := LookupJob(job.ID); err != nil || cwd != f.plain {
		t.Fatalf("new job lookup %q %v", cwd, err)
	}
	if conflicts := ProtocolConflicts(Selection{Protocol: ProtocolCatalog, Root: f.state}); len(conflicts) != 0 {
		t.Fatalf("a catalog write recreated retired indexes: %v", conflicts)
	}
	// A late running save cannot replace the terminal winner.
	done := JobIndexEntry(job)
	done.Status = StatusComplete
	if _, err := WriteIndexedJob(done); err != nil {
		t.Fatal(err)
	}
	late := JobIndexEntry(job)
	late.Status = StatusRunning
	if _, err := WriteIndexedJob(late); err != nil {
		t.Fatal(err)
	}
	if e, _, _ := ReadIndexedJob(job.ID); e.Status != StatusComplete {
		t.Fatalf("a late save replaced the terminal winner: %s", e.Status)
	}
}

// An older writer recreating a retired index after activation is a protocol
// conflict: new starts refuse until it is reconciled.
func TestRetiredIndexReappearingRefusesAdmission(t *testing.T) {
	f := newCatalogFixture(t)
	activate(t)
	sel, _ := CurrentSelection()
	if err := AdmitLaunch(sel); err != nil {
		t.Fatalf("clean root refused: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(f.state, "index", "jobs"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := AdmitLaunch(sel); err == nil || !strings.Contains(err.Error(), "protocol conflict") {
		t.Fatalf("conflict admitted: %v", err)
	}
}

// Writers exclude activation and activation excludes writers: a shared hold
// defers activation; an exclusive hold makes a writer report busy.
func TestModeGuardExcludesWritersAndActivation(t *testing.T) {
	f := newCatalogFixture(t)
	held := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error)
	go func() {
		done <- WithMode(func(Selection) error { close(held); <-release; return nil })
	}()
	<-held
	rep, err := Activate(ActivateOptions{Window: time.Minute, AssumeNoOlderWriters: "test"})
	if err == nil || rep.Outcome != "deferred" {
		t.Fatalf("activation ran past a writer: %+v %v", rep, err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if sel, _ := CurrentSelection(); sel.Protocol != ProtocolFile {
		t.Fatalf("deferred activation selected %s", sel.Protocol)
	}
	mode, err := TryExclusiveMode(f.state, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	prior := modeWait
	modeWait = 50 * time.Millisecond
	t.Cleanup(func() { modeWait = prior })
	err = WithMode(func(Selection) error { return nil })
	mode.Release()
	if !errors.Is(err, ErrModeBusy) || !errors.Is(err, ErrLockBusy) {
		t.Fatalf("writer under activation: %v", err)
	}
	// A job lock waits for the guard first, so it reports the same retry.
	store := NewStore(f.repo)
	mode, _ = TryExclusiveMode(f.state, time.Second)
	err = store.WithJobLock(f.ids["main-done"], func() error { return nil })
	mode.Release()
	if !errors.Is(err, ErrModeBusy) {
		t.Fatalf("job lock under activation: %v", err)
	}
}

// A window that runs out aborts to files: no selection, no catalog left.
func TestActivationAbortLeavesFilesAuthoritative(t *testing.T) {
	f := newCatalogFixture(t)
	rep, err := Activate(ActivateOptions{Window: time.Nanosecond, AssumeNoOlderWriters: "test"})
	if err == nil || rep.Outcome != "aborted" {
		t.Fatalf("activation past its window: %+v %v", rep, err)
	}
	if sel, _ := CurrentSelection(); sel.Protocol != ProtocolFile {
		t.Fatalf("aborted activation selected %s", sel.Protocol)
	}
	for _, side := range []string{"", "-wal", "-shm"} {
		if _, err := os.Stat(filepath.Join(f.state, "index", catalogFile+side)); !os.IsNotExist(err) {
			t.Fatalf("aborted catalog left %s: %v", side, err)
		}
	}
	if _, err := os.Stat(filepath.Join(f.state, "index", "jobs")); err != nil {
		t.Fatalf("legacy index moved by an aborted activation: %v", err)
	}
}

// Private files, WAL, the version at open, read-only opens after the last
// writer closed in a directory the reader cannot write, and major refusal.
func TestCatalogStorageAndVersions(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "jobs.sqlite")
	c, err := InitCatalog(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Write(func(tx *sql.Tx) error {
		r := CatalogRow{ID: "20261218T000000Z-00000001", CWD: dir, Source: "record", Status: StatusComplete, IndexedAt: time.Now()}
		return putRow(tx, r)
	}); err != nil {
		t.Fatal(err)
	}
	c.Close()
	if runtime.GOOS != "windows" {
		for _, side := range []string{"", "-wal", "-shm"} {
			info, err := os.Stat(path + side)
			if err != nil {
				t.Fatalf("persisted WAL side file %s: %v", side, err)
			}
			if info.Mode().Perm()&0o077 != 0 {
				t.Fatalf("%s is %v, want user-only", side, info.Mode().Perm())
			}
		}
		if err := os.Chmod(dir, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.Chmod(dir, 0o700) })
	}
	ro, err := OpenCatalogReadOnly(path)
	if err != nil {
		t.Fatalf("read-only open after last close: %v", err)
	}
	rows, err := ro.Query(CatalogQuery{})
	ro.Close()
	if err != nil || len(rows) != 1 {
		t.Fatalf("read-only query: %d %v", len(rows), err)
	}
	if runtime.GOOS != "windows" {
		os.Chmod(dir, 0o700)
	}
	w, err := OpenCatalog(path, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.conn.ExecContext(t.Context(), "PRAGMA user_version=131072"); err != nil {
		t.Fatal(err)
	}
	w.Close()
	if _, err := OpenCatalog(path, false); err == nil || !strings.Contains(err.Error(), "major 2") {
		t.Fatalf("major 2 opened: %v", err)
	}
}

// A newer minor's column and payload member survive this binary's rewrite,
// and this binary accepts the higher minor.
func TestHigherMinorFieldsSurviveRewrite(t *testing.T) {
	f := newCatalogFixture(t)
	activate(t)
	sel, _ := CurrentSelection()
	id := f.ids["plain-failed"]
	w, err := OpenCatalog(sel.CatalogPath(), true)
	if err != nil {
		t.Fatal(err)
	}
	err = w.Write(func(tx *sql.Tx) error {
		if _, err := tx.Exec(`ALTER TABLE jobs ADD COLUMN future TEXT DEFAULT 'kept'`); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE jobs SET payload = json_set(payload, '$.future_member', 7), future = 'newer' WHERE id = ?`, id); err != nil {
			return err
		}
		_, err := tx.Exec("PRAGMA user_version=" + "65537")
		return err
	})
	w.Close()
	if err != nil {
		t.Fatal(err)
	}
	closeCatalogHandles()
	closeReadHandles()
	entry, _, err := ReadIndexedJob(id)
	if err != nil {
		t.Fatal(err)
	}
	entry.Summary = "rewritten by minor 0"
	if _, err := WriteIndexedJob(entry); err != nil {
		t.Fatalf("minor 0 refused minor 1: %v", err)
	}
	r, err := OpenCatalogReadOnly(sel.CatalogPath())
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	var payload, future string
	if err := r.conn.QueryRowContext(t.Context(), `SELECT payload, future FROM jobs WHERE id = ?`, id).Scan(&payload, &future); err != nil {
		t.Fatal(err)
	}
	if future != "newer" || !strings.Contains(payload, `"future_member":7`) || !strings.Contains(payload, "rewritten by minor 0") {
		t.Fatalf("newer fields lost: future=%q payload=%s", future, payload)
	}
}

// Bounded maintenance removes at most its budget, reports the backlog a
// shortened retention leaves, skips protected folders and finishes later.
func TestBoundedMaintenanceAfterRetentionCut(t *testing.T) {
	f := newCatalogFixture(t)
	for i := 0; i < 9; i++ {
		job, err := NewStore(f.plain).Create(f.plain, ExecSpec{Agent: "claude"}, "old")
		if err != nil {
			t.Fatal(err)
		}
		job.Status = StatusComplete
		if err := NewStore(f.plain).Save(job); err != nil {
			t.Fatal(err)
		}
		if _, err := WriteIndexedJob(JobIndexEntry(job)); err != nil {
			t.Fatal(err)
		}
	}
	activate(t)
	sel, _ := CurrentSelection()
	time.Sleep(20 * time.Millisecond)
	t.Setenv("PEERAGENT_JOB_RETENTION", "10ms")
	rep, err := MaintainCatalog(sel, LaunchMaintenanceBudget, false)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Removed != LaunchMaintenanceBudget || rep.BacklogFolders < 9 {
		t.Fatalf("first pass %+v", rep)
	}
	for i := 0; i < 5; i++ {
		if _, err := MaintainCatalog(sel, LaunchMaintenanceBudget, false); err != nil {
			t.Fatal(err)
		}
	}
	// The parked turn's folder is protected; everything else terminal and
	// owned is gone, and its row keeps its compact metadata.
	if _, err := os.Stat(filepath.Join(NewStore(f.repo).Root, f.ids["main-done"])); err != nil {
		t.Fatalf("protected parked folder removed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(NewStore(f.plain).Root, f.ids["plain-failed"])); !os.IsNotExist(err) {
		t.Fatalf("due folder kept: %v", err)
	}
	if e, found, err := ReadIndexedJob(f.ids["plain-failed"]); err != nil || !found || e.Status != StatusFailed {
		t.Fatalf("compact metadata lost with the folder: %+v %v %v", e, found, err)
	}
	if _, err := os.Stat(filepath.Join(NewStore(f.repo).Root, f.ids["main-running"])); err != nil {
		t.Fatalf("running folder removed: %v", err)
	}
}

// A removal interrupted after its source went but before its row was
// cleared is finished by the next recovery, never lost or repeated.
func TestInterruptedRemovalRecovers(t *testing.T) {
	f := newCatalogFixture(t)
	activate(t)
	sel, _ := CurrentSelection()
	c, err := catalogFor(sel, false)
	if err != nil {
		t.Fatal(err)
	}
	id := f.ids["plain-failed"]
	dir := filepath.Join(NewStore(f.plain).Root, id)
	if err := markRemoval(c, "folder", id, dir, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	// The crash: the row still names the folder.
	n, err := RecoverRemovals(sel)
	if err != nil || n != 1 {
		t.Fatalf("recovered %d, %v", n, err)
	}
	row, found, err := CatalogJob(sel, id)
	if err != nil || !found || row.RecordDir != "" {
		t.Fatalf("row after recovery %+v %v %v", row, found, err)
	}
	if n, _ := RecoverRemovals(sel); n != 0 {
		t.Fatalf("a finished removal recovered again")
	}
}
