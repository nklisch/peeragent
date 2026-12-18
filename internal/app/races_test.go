package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/nklisch/peeragent/internal/jobs"
	"github.com/nklisch/peeragent/internal/result"
	_ "modernc.org/sqlite"
)

// catalogRoot is an isolated state root switched to the catalog, with one
// plain folder for jobs.
func catalogRoot(t *testing.T) (string, jobs.Selection) {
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
	if _, err := jobs.Activate(jobs.ActivateOptions{Window: time.Minute, AssumeNoOlderWriters: "isolated test root"}); err != nil {
		t.Fatal(err)
	}
	sel, err := jobs.CurrentSelection()
	if err != nil || !sel.Catalogued() {
		t.Fatalf("selection %+v %v", sel, err)
	}
	return cwd, sel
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

func catalogRow(t *testing.T, sel jobs.Selection, id string) jobs.CatalogRow {
	t.Helper()
	row, found, err := jobs.CatalogJob(sel, id)
	if err != nil || !found {
		t.Fatalf("row %s: %v %v", id, found, err)
	}
	return row
}

// Cancellation and a natural finish race: exactly one terminal winner, and
// job.json, result.json and the catalog row agree on it.
func TestCancelRacingFinishLeavesOneWinner(t *testing.T) {
	cwd, sel := catalogRoot(t)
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
		if row := catalogRow(t, sel, job.ID); row.Status != final.Status || row.Pending {
			t.Fatalf("catalog %s pending=%v, record %s", row.Status, row.Pending, final.Status)
		}
	}
}

// The launcher dies before spawning: once its identity is provably gone the
// start is settled by a writer, and a late child of that attempt is refused.
// A child that registered first keeps the job (the other order).
func TestAbandonedStartAndDelayedChild(t *testing.T) {
	cwd, sel := catalogRoot(t)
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
	if row := catalogRow(t, sel, job.ID); row.Status != jobs.StatusInterrupted {
		t.Fatalf("catalog still says %s", row.Status)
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
// reconciling writer adopts the result, and the catalog follows it.
func TestWriterKilledAfterLocalResult(t *testing.T) {
	cwd, sel := catalogRoot(t)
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
	if row := catalogRow(t, sel, job.ID); row.Status != jobs.StatusComplete || row.Pending {
		t.Fatalf("catalog %s pending=%v", row.Status, row.Pending)
	}
}

// A writer killed after archiving a removed job's result: the archive wins
// over a later contender, and the catalog settles from it.
func TestArchivedResultWinsAfterFolderRemoval(t *testing.T) {
	cwd, sel := catalogRoot(t)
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
	if settled, err := reconcileCandidate(catalogRow(t, sel, job.ID)); err != nil || !settled {
		t.Fatalf("candidate not settled from its archive: %v %v", settled, err)
	}
	if row := catalogRow(t, sel, job.ID); row.Status != jobs.StatusComplete {
		t.Fatalf("catalog %s", row.Status)
	}
}

// A dead owner's lock seen through a read is reported, never removed by
// the read; the writer's repair clears it and the next read is clean.
func TestStaleOwnerThroughReadThenRepair(t *testing.T) {
	cwd, _ := catalogRoot(t)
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

// A crash between a settled record's file write and its commit leaves the
// row pending, listed as active; the next maintenance pass republishes it.
func TestInterruptedCommitLeavesPendingUntilRepair(t *testing.T) {
	cwd, sel := catalogRoot(t)
	job := runningJob(t, cwd, nil, nil)
	store := jobs.NewStore(cwd)
	// The writer marks pending, writes the files, and dies before publishing.
	err := store.WithJobLock(job.ID, func() error {
		if err := jobs.MarkPendingForTest(sel, job.ID); err != nil {
			return err
		}
		current, err := store.Load(job.ID)
		if err != nil {
			return err
		}
		current.Status = jobs.StatusFailed
		return store.Save(current)
	})
	if err != nil {
		t.Fatal(err)
	}
	if row := catalogRow(t, sel, job.ID); !row.Pending || row.Status != jobs.StatusRunning {
		t.Fatalf("row after the crash %+v", row)
	}
	env, err := NewService(Options{}).QueryJobs(JobQuery{Checkouts: []string{cwd}, Snapshot: true, Active: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := rowsByID(env)[job.ID]; !ok {
		t.Fatal("a pending row was hidden from the active snapshot")
	}
	if rep, err := jobs.MaintainCatalog(sel, 0, false); err != nil || rep.PendingRepaired != 1 {
		t.Fatalf("pass %+v %v", rep, err)
	}
	if row := catalogRow(t, sel, job.ID); row.Pending || row.Status != jobs.StatusFailed {
		t.Fatalf("row after repair %+v", row)
	}
}

// Mail sent to a job and a cursor that moves are published with the job
// still locked; a child writing its own folder publishes nothing, and its
// parent's next publication resamples.
func TestMailboxChangesPublishAndChildWritesResample(t *testing.T) {
	cwd, sel := catalogRoot(t)
	self := jobs.SelfIdentity()
	job := runningJob(t, cwd, &self, nil)
	store := jobs.NewStore(cwd)
	send := func(s jobs.Store, text string) {
		t.Helper()
		if err := s.WithJobLock(job.ID, func() error {
			return s.AppendMessageLocked(job.ID, "inbox", jobs.Message{Time: time.Now().UTC(), From: "test", Text: text})
		}); err != nil {
			t.Fatal(err)
		}
	}
	send(store, "one")
	row := catalogRow(t, sel, job.ID)
	if row.Payload.Messages == nil || row.Payload.Messages.InboxUnread != 1 || row.Payload.MessagesAt == nil {
		t.Fatalf("tell not published: %+v", row.Payload)
	}
	local := jobs.LocalStore(filepath.Dir(filepath.Dir(job.LogPath)))
	send(local, "two")
	if row := catalogRow(t, sel, job.ID); row.Payload.Messages.InboxUnread != 1 {
		t.Fatalf("a child's local write published: %+v", row.Payload.Messages)
	}
	if err := store.WithJobLock(job.ID, func() error { store.Resample(job.ID); return nil }); err != nil {
		t.Fatal(err)
	}
	if row := catalogRow(t, sel, job.ID); row.Payload.Messages.InboxUnread != 2 {
		t.Fatalf("the parent did not resample: %+v", row.Payload.Messages)
	}
}

// A listing's read transaction has ended before it returns: a commit and a
// full passive checkpoint go through while its handle stays open.
func TestListingReleasesItsReadTransaction(t *testing.T) {
	cwd, sel := catalogRoot(t)
	runningJob(t, cwd, nil, nil)
	if _, err := NewService(Options{}).QueryJobs(JobQuery{Checkouts: []string{cwd}, Snapshot: true}); err != nil {
		t.Fatal(err)
	}
	runningJob(t, cwd, nil, nil)
	db, err := sql.Open("sqlite", "file:"+sel.CatalogPath()+"?mode=rw")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var busy, logFrames, done int
	if err := db.QueryRow("PRAGMA wal_checkpoint(PASSIVE)").Scan(&busy, &logFrames, &done); err != nil {
		t.Fatal(err)
	}
	if busy != 0 || logFrames != done {
		t.Fatalf("a reader still holds a snapshot: busy=%d log=%d checkpointed=%d", busy, logFrames, done)
	}
}

// An abandoned older start (no worker, no starter, no pid) is settled by the
// explicit operation, then forgotten with every index entry naming it; a
// running job with a live worker and a parked turn are refused.
func TestSettleAndForgetAbandonedStarts(t *testing.T) {
	for _, protocol := range []string{"file", "catalog"} {
		t.Run(protocol, func(t *testing.T) {
			var cwd string
			var sel jobs.Selection
			if protocol == "catalog" {
				cwd, sel = catalogRoot(t)
			} else {
				root := t.TempDir()
				t.Setenv("PEERAGENT_STATE_DIR", filepath.Join(root, "state"))
				cwd = filepath.Join(root, "work")
				if err := os.Mkdir(cwd, 0o755); err != nil {
					t.Fatal(err)
				}
			}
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
			_ = sel
		})
	}
}

// A record whose recorded folder no longer leads to its store is reached by
// its record root: the same settlement and removal, under the same locks.
func TestForgetByRecordRoot(t *testing.T) {
	cwd, _ := catalogRoot(t)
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
