package app

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"

	"github.com/nklisch/peeragent/internal/jobs"
	"github.com/nklisch/peeragent/internal/result"
)

// isolatedRoot is an isolated state root with one plain folder for jobs.
func isolatedRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("PEERAGENT_STATE_DIR", filepath.Join(root, "state"))
	cwd := filepath.Join(root, "work")
	if err := os.Mkdir(cwd, 0o755); err != nil {
		t.Fatal(err)
	}
	return cwd
}

func deadIdentity(t *testing.T) jobs.ProcessIdentity {
	t.Helper()
	cmd := exec.Command("true")
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	self := jobs.SelfIdentity()
	return jobs.ProcessIdentity{PID: cmd.Process.Pid, BootID: self.BootID, StartTime: "1"}
}

func runningJob(t *testing.T, cwd string, worker *jobs.ProcessIdentity, starter *jobs.ProcessIdentity) jobs.Job {
	t.Helper()
	store := jobs.NewStore(cwd)
	job, err := store.Create(cwd, jobs.ExecSpec{Agent: "codex", Model: "luna"}, "task")
	if err != nil {
		t.Fatal(err)
	}
	job.Worker = worker
	if starter != nil {
		job.Starter = starter
	}
	if err := store.Save(job); err != nil {
		t.Fatal(err)
	}
	if _, err := jobs.WriteIndexedJob(jobs.JobIndexEntry(job)); err != nil {
		t.Fatal(err)
	}
	return job
}

func indexedEntry(t *testing.T, id string) jobs.IndexedJob {
	t.Helper()
	entry, found, err := jobs.ReadIndexedJob(id)
	if err != nil || !found {
		t.Fatalf("indexed job %s: found=%v err=%v", id, found, err)
	}
	return entry
}

// Cancellation and a natural finish race: exactly one terminal winner, and
// job.json, result.json and index/jobs agree on it.
func TestCancelRacingFinishLeavesOneWinner(t *testing.T) {
	cwd := isolatedRoot(t)
	svc := NewService(Options{ProcessController: &fakeProcessController{}})
	for i := 0; i < 8; i++ {
		self := jobs.SelfIdentity()
		job := runningJob(t, cwd, &self, nil)
		store := jobs.NewStore(cwd)
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			res := result.Result{Status: result.StatusSuccess, Summary: "done", ChangedFiles: []string{}, Verification: []result.Verification{}}
			_ = FinishJob(store, job, res)
		}()
		go func() {
			defer wg.Done()
			_, _ = svc.CancelJob(context.Background(), JobRequest{CWD: cwd, JobID: job.ID})
		}()
		wg.Wait()
		final, err := store.Load(job.ID)
		if err != nil {
			t.Fatal(err)
		}
		stored, exists, err := readStoredResult(final.ResultPath)
		if err != nil || !exists {
			t.Fatalf("no result: %v", err)
		}
		if JobStatusFromResult(stored.Status) != final.Status {
			t.Fatalf("result %s, record %s", stored.Status, final.Status)
		}
		if entry := indexedEntry(t, job.ID); entry.Status != final.Status {
			t.Fatalf("index %s, record %s", entry.Status, final.Status)
		}
	}
}

// The launcher dies before spawning: once its identity is provably gone the
// start is settled by a writer, and a late child of that attempt is refused.
// A child that registered first keeps the job (the other order).
func TestAbandonedStartAndDelayedChild(t *testing.T) {
	cwd := isolatedRoot(t)
	dead := deadIdentity(t)
	job := runningJob(t, cwd, nil, &dead)
	store := jobs.NewStore(cwd)
	if gone, err := store.WorkerGone(job); err != nil || !gone {
		t.Fatalf("abandoned start not recognized: %v %v", gone, err)
	}
	settled, err := reconcileWorker(store, job)
	if err != nil || settled.Status != jobs.StatusInterrupted {
		t.Fatalf("settled %s %v", settled.Status, err)
	}
	res, _, _ := readStoredResult(settled.ResultPath)
	if res.Metadata.StopReason != "launch_abandoned" {
		t.Fatalf("stop reason %q", res.Metadata.StopReason)
	}
	if err := store.RegisterWorker(job.ID, job.Attempt, jobs.SelfIdentity()); !errors.Is(err, jobs.ErrAttemptSuperseded) {
		t.Fatalf("a late child registered on a settled start: %v", err)
	}
	if entry := indexedEntry(t, job.ID); entry.Status != jobs.StatusInterrupted {
		t.Fatalf("index still says %s", entry.Status)
	}

	// The other order: the child registers before recovery looks.
	other := runningJob(t, cwd, nil, &dead)
	if err := store.RegisterWorker(other.ID, other.Attempt, jobs.SelfIdentity()); err != nil {
		t.Fatal(err)
	}
	current, _ := store.Load(other.ID)
	if after, err := reconcileWorker(store, current); err != nil || after.Status != jobs.StatusRunning {
		t.Fatalf("a registered live worker was settled: %s %v", after.Status, err)
	}
	// The parent's publication of the same child is accepted; another
	// process, or a superseded attempt, is not.
	if err := store.RegisterWorker(other.ID, other.Attempt, jobs.SelfIdentity()); err != nil {
		t.Fatalf("identical registration refused: %v", err)
	}
	if err := store.RegisterWorker(other.ID, other.Attempt, dead); !errors.Is(err, jobs.ErrAttemptSuperseded) {
		t.Fatalf("a second worker registered: %v", err)
	}
	// A worker that finished before its launcher noted it is no failed launch.
	finished := other
	if finished, err = store.Load(other.ID); err != nil {
		t.Fatal(err)
	}
	finished.Status = jobs.StatusComplete
	if err := store.Save(finished); err != nil {
		t.Fatal(err)
	}
	if err := store.RegisterWorker(other.ID, other.Attempt, jobs.SelfIdentity()); err != nil {
		t.Fatalf("a quick worker: %v", err)
	}
	if err := store.RegisterWorker(other.ID, "an-older-attempt", jobs.SelfIdentity()); !errors.Is(err, jobs.ErrAttemptSuperseded) {
		t.Fatalf("a superseded attempt registered: %v", err)
	}
	// A live starter with no worker yet is still starting, never settled.
	starting := runningJob(t, cwd, nil, nil)
	if gone, _ := store.WorkerGone(starting); gone {
		t.Fatal("a start whose launcher lives was treated as lost")
	}
}

// A writer killed after its local result.json and before job.json: the
// reconciling writer adopts the result, and index/jobs follows it.
func TestWriterKilledAfterLocalResult(t *testing.T) {
	cwd := isolatedRoot(t)
	dead := deadIdentity(t)
	job := runningJob(t, cwd, &dead, nil)
	res := result.Result{Status: result.StatusSuccess, Summary: "kept", ChangedFiles: []string{}, Verification: []result.Verification{},
		Metadata: result.Metadata{JobID: job.ID, CWD: cwd}}
	encoded, _ := result.FormatJSON(res)
	if err := jobs.AtomicWriteFile(job.ResultPath, encoded, 0o644); err != nil {
		t.Fatal(err)
	}
	settled, err := reconcileWorker(jobs.NewStore(cwd), job)
	if err != nil || settled.Status != jobs.StatusComplete {
		t.Fatalf("result not adopted: %s %v", settled.Status, err)
	}
	if entry := indexedEntry(t, job.ID); entry.Status != jobs.StatusComplete {
		t.Fatalf("index status %s", entry.Status)
	}
}

// A writer killed after archiving a removed job's result: the archive wins
// over a later contender, and the index settles from it.
func TestArchivedResultWinsAfterFolderRemoval(t *testing.T) {
	cwd := isolatedRoot(t)
	dead := deadIdentity(t)
	job := runningJob(t, cwd, &dead, nil)
	first := result.Result{Status: result.StatusSuccess, Summary: "first", ChangedFiles: []string{}, Verification: []result.Verification{},
		Metadata: result.Metadata{JobID: job.ID, CWD: cwd}}
	encoded, _ := result.FormatJSON(first)
	if err := jobs.ArchiveResult(job.ID, encoded); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Dir(job.LogPath)); err != nil {
		t.Fatal(err)
	}
	late := result.Result{Status: result.StatusFailed, Summary: "late", ChangedFiles: []string{}, Verification: []result.Verification{},
		Metadata: result.Metadata{JobID: job.ID, CWD: cwd}}
	if err := keepRemovedJobResult(job, late); err != nil {
		t.Fatal(err)
	}
	data, _ := jobs.ReadArchivedResult(job.ID)
	var kept result.Result
	if json.Unmarshal(data, &kept) != nil || kept.Summary != "first" {
		t.Fatalf("archive replaced: %s", data)
	}
	if _, err := os.Stat(filepath.Dir(job.LogPath)); !os.IsNotExist(err) {
		t.Fatalf("the removed folder was recreated: %v", err)
	}
	writeBackGoneRunning(indexedEntry(t, job.ID))
	if entry := indexedEntry(t, job.ID); entry.Status != jobs.StatusComplete {
		t.Fatalf("index status %s, want complete", entry.Status)
	}
}

// A dead owner's lock seen through a read is reported, never removed by
// the read; the writer's repair clears it and the next read is clean.
func TestStaleOwnerThroughReadThenRepair(t *testing.T) {
	cwd := isolatedRoot(t)
	self := jobs.SelfIdentity()
	job := runningJob(t, cwd, &self, nil)
	dir := filepath.Dir(job.LogPath)
	owner, _ := json.Marshal(deadIdentity(t))
	if err := os.WriteFile(filepath.Join(dir, "lock"), owner, 0o600); err != nil {
		t.Fatal(err)
	}
	obs, err := jobs.ObserveJob(dir, jobs.ObserveOptions{Mailbox: true, Turn: true})
	if err != nil || !obs.StaleOwner {
		t.Fatalf("stale owner not reported: %+v %v", obs, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "lock")); err != nil {
		t.Fatal("a read removed the stale lock")
	}
	if _, err := RepairJob(job.ID, cwd); err != nil {
		t.Fatal(err)
	}
	obs, err = jobs.ObserveJob(dir, jobs.ObserveOptions{Mailbox: true, Turn: true})
	if err != nil || obs.StaleOwner || obs.Busy {
		t.Fatalf("after repair: %+v %v", obs, err)
	}
}

// An abandoned older start (no worker, no starter, no pid) is settled by the
// explicit operation, then forgotten with every index entry naming it; a
// running job with a live worker and a parked turn are refused.
func TestSettleAndForgetAbandonedStarts(t *testing.T) {
	cwd := isolatedRoot(t)
	store := jobs.NewStore(cwd)
	orphan := runningJob(t, cwd, nil, nil)
	orphan.Starter, orphan.Attempt = nil, ""
	if err := store.Save(orphan); err != nil {
		t.Fatal(err)
	}
	self := jobs.SelfIdentity()
	live := runningJob(t, cwd, &self, nil)
	if _, err := SettleAbandonedStart(live.ID, cwd); err == nil {
		t.Fatal("a live worker's job was settled as abandoned")
	}
	if err := store.Forget(live.ID); err == nil {
		t.Fatal("a running job was forgotten")
	}
	if _, err := SettleAbandonedStart(orphan.ID, cwd); err != nil {
		t.Fatal(err)
	}
	if err := store.Forget(orphan.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Dir(orphan.LogPath)); !os.IsNotExist(err) {
		t.Fatalf("record kept: %v", err)
	}
	if e, found, _ := jobs.ReadIndexedJob(orphan.ID); found {
		t.Fatalf("index entry kept: %+v", e)
	}
	if data, _ := jobs.ReadArchivedResult(orphan.ID); data != nil {
		t.Fatal("archive kept")
	}
	if cwd2, _ := jobs.LookupJob(live.ID); cwd2 == "" {
		t.Fatal("the live job's entry went too")
	}
}

// A record whose recorded folder no longer leads to its store is reached by
// its record root: the same settlement and removal, under the same locks.
func TestForgetByRecordRoot(t *testing.T) {
	cwd := isolatedRoot(t)
	job := runningJob(t, cwd, nil, nil)
	job.Starter, job.Attempt, job.CWD = nil, "", "/repo"
	store := jobs.NewStore(cwd)
	if err := store.Save(job); err != nil {
		t.Fatal(err)
	}
	at := jobs.StoreAt(filepath.Dir(filepath.Dir(job.LogPath)))
	if _, err := SettleAbandonedStartIn(at, job.ID); err != nil {
		t.Fatal(err)
	}
	if err := at.Forget(job.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Dir(job.LogPath)); !os.IsNotExist(err) {
		t.Fatalf("record kept: %v", err)
	}
}
