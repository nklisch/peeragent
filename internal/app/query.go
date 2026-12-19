package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/nklisch/peeragent/internal/jobs"
	"github.com/nklisch/peeragent/internal/result"
	"github.com/nklisch/peeragent/internal/version"
)

// The scoped job query serves `peeragent list` with --repo, repeatable
// --checkout and --record-root, --session, --active, --since and one source:
//
//   - --snapshot: the published index, every running candidate's recorded
//     worker identity checked now. On a file-protocol root it is served by a
//     labeled physical scan.
//   - --live --active: index candidates plus every unindexed directory name in
//     the requested stores, inspected physically; settled history unopened.
//   - --live: full physical discovery of the requested stores.
//
// A query takes no job lock, acknowledges no mail, clears no claim, promotes
// no archive and repairs nothing: actions recheck at use.

// QuerySchema versions the envelope.
const QuerySchema = "peeragent.jobs/1"

// JobQuery is one scoped request.
type JobQuery struct {
	Repo        string
	Checkouts   []string
	RecordRoots []string
	Session     string
	Active      bool
	Live        bool
	Snapshot    bool
	Since       *time.Time
	// Progress adds a bounded agent.log tail read for running rows.
	Progress bool
}

// QueryRow is a listing row with the query's additive fields.
type QueryRow struct {
	result.JobStatus
	Checkout        string     `json:"checkout,omitempty"`
	RecordDir       *string    `json:"record_dir"`
	RecordDirReason string     `json:"record_dir_reason,omitempty"`
	Source          string     `json:"source"`
	Worker          string     `json:"worker,omitempty"`
	IndexedAt       *time.Time `json:"indexed_at,omitempty"`
	ObservedAt      *time.Time `json:"observed_at,omitempty"`
	Busy            bool       `json:"busy,omitempty"`
	StaleLock       bool       `json:"stale_lock,omitempty"`
	RepairCommand   string     `json:"repair_command,omitempty"`
}

// QueryScope echoes what was searched.
type QueryScope struct {
	Repo             string     `json:"repo,omitempty"`
	Checkouts        []string   `json:"checkouts"`
	RemovedCheckouts []string   `json:"removed_checkouts,omitempty"`
	RecordRoots      []string   `json:"record_roots,omitempty"`
	Session          string     `json:"session,omitempty"`
	Active           bool       `json:"active,omitempty"`
	Since            *time.Time `json:"since,omitempty"`
}

// QueryCoverage says how complete the enumeration was.
type QueryCoverage struct {
	Examined     []string `json:"roots_examined"`
	Missing      []string `json:"roots_missing,omitempty"`
	Inaccessible []string `json:"roots_inaccessible,omitempty"`
	Unresolved   []string `json:"membership_unresolved,omitempty"`
	// IndexComplete: every indexed row in scope was read. PhysicalComplete:
	// every requested store was enumerated. Complete: the requested source's
	// enumeration finished.
	IndexComplete    bool           `json:"index_complete"`
	PhysicalComplete bool           `json:"physical_complete"`
	Complete         bool           `json:"complete"`
	Limitations      []string       `json:"limitations,omitempty"`
	Counts           map[string]int `json:"counts"`
}

// QueryError is one typed cause.
type QueryError struct {
	Kind    string `json:"kind"`
	Scope   string `json:"scope,omitempty"`
	ID      string `json:"id,omitempty"`
	Message string `json:"message"`
}

// QueryEnvelope is the structured reply: one object even with no rows.
type QueryEnvelope struct {
	Schema     string        `json:"schema"`
	Source     string        `json:"source"`
	Protocol   string        `json:"protocol"`
	Version    string        `json:"version"`
	Scope      QueryScope    `json:"scope"`
	ObservedAt time.Time     `json:"observed_at"`
	Coverage   QueryCoverage `json:"coverage"`
	Errors     []QueryError  `json:"errors"`
	Rows       []QueryRow    `json:"rows"`
}

type queryRun struct {
	q                 JobQuery
	env               *QueryEnvelope
	mu                sync.Mutex
	sessions          map[string][]jobs.JobRef
	runningCandidates map[string]jobs.IndexedJob
	parkedCandidates  map[string]bool
	fileIndexReady    bool
}

func (r *queryRun) count(name string, n int) {
	r.mu.Lock()
	r.env.Coverage.Counts[name] += n
	r.mu.Unlock()
}

func (r *queryRun) fail(kind, scope, id, msg string) {
	r.mu.Lock()
	r.env.Errors = append(r.env.Errors, QueryError{Kind: kind, Scope: scope, ID: id, Message: msg})
	r.mu.Unlock()
}

// QueryJobs answers one scoped request.
func (s *Service) QueryJobs(q JobQuery) (QueryEnvelope, error) {
	env := QueryEnvelope{Schema: QuerySchema, Version: version.Version, Errors: []QueryError{}, Rows: []QueryRow{},
		Coverage: QueryCoverage{Examined: []string{}, Counts: map[string]int{}}}
	run := &queryRun{q: q, env: &env}
	sel, err := jobs.CurrentSelection()
	if err != nil {
		return env, err
	}
	env.Protocol = string(sel.Protocol)
	switch {
	case q.Snapshot:
		env.Source = "index"
	case q.Live && q.Active:
		env.Source = "active"
	default:
		env.Source = "physical"
	}
	env.Scope = QueryScope{Session: q.Session, Active: q.Active, Since: q.Since, RecordRoots: q.RecordRoots, Checkouts: []string{}}

	checkouts := append([]string(nil), q.Checkouts...)
	repoKey := ""
	if q.Repo != "" {
		rs, ok, err := jobs.ResolveRepo(q.Repo)
		switch {
		case err != nil:
			run.fail("repository_links", q.Repo, "", err.Error())
		case !ok:
			run.fail("not_repository", q.Repo, "", "not inside a Git repository: listing it as one checkout")
			checkouts = append(checkouts, q.Repo)
		default:
			env.Scope.Repo = rs.CommonDir
			repoKey = rs.CommonDir
			checkouts = append(checkouts, rs.Live...)
			checkouts = append(checkouts, rs.Removed...)
			env.Scope.RemovedCheckouts = rs.Removed
			env.Coverage.Unresolved = append(env.Coverage.Unresolved, rs.Unchecked...)
		}
	}
	if q.Session != "" && len(checkouts) == 0 && len(q.RecordRoots) == 0 {
		// A session alone is searched where its recorded jobs ran.
		refs, complete, err := jobs.SessionIndex(q.Session)
		if err != nil {
			run.fail("session_index", "", "", err.Error())
		}
		for _, ref := range refs {
			checkouts = append(checkouts, ref.CWD)
		}
		if !complete {
			env.Coverage.Unresolved = append(env.Coverage.Unresolved, "session "+q.Session+": membership not marked complete")
		}
	}
	checkouts = uniqueStrings(checkouts)
	env.Scope.Checkouts = checkouts
	env.ObservedAt = time.Now().UTC()

	indexed := map[string]jobs.CatalogRow{}
	indexOK := false
	if sel.Catalogued() && (q.Snapshot || q.Active || q.Live) {
		rows, err := run.readIndex(sel, checkouts, repoKey)
		if err != nil {
			run.fail("index_unreadable", "", "", err.Error())
			env.Coverage.Limitations = append(env.Coverage.Limitations, "the catalog could not be read: physical discovery within the requested stores only")
		} else {
			indexOK = true
			for _, r := range rows {
				indexed[r.ID] = r
			}
		}
	}
	env.Coverage.IndexComplete = indexOK

	if !sel.Catalogued() && q.Live {
		if running, err := jobs.FileRunningCandidates(); err != nil {
			run.fail("index_unreadable", "", "", err.Error())
		} else {
			run.runningCandidates = running
			if q.Active {
				if parked, err := jobs.OpenContinuations(); err != nil {
					run.fail("index_unreadable", "", "", err.Error())
				} else {
					run.parkedCandidates = make(map[string]bool, len(parked))
					for _, ref := range parked {
						run.parkedCandidates[ref.ID] = true
					}
					run.fileIndexReady = true
				}
			}
		}
	}

	rows := map[string]QueryRow{}
	physicalOK := true
	switch {
	case q.Snapshot && indexOK:
		for _, r := range indexed {
			rows[r.ID] = run.indexRow(r, true)
		}
		physicalOK = false
		env.Coverage.Limitations = append(env.Coverage.Limitations, "dated index observation: a job outside the index can exist; running workers were checked now")
	case q.Snapshot:
		if !sel.Catalogued() {
			env.Coverage.Limitations = append(env.Coverage.Limitations, "this state root serves the file protocol: the snapshot is served by a physical scan")
		}
		physicalOK = run.physical(checkouts, q.RecordRoots, nil, nil, rows)
	case q.Live && q.Active:
		var members map[string]bool
		var catalogIndex map[string]jobs.CatalogRow
		if indexOK {
			catalogIndex = indexed
			if members, err = jobs.CatalogMembership(sel, checkouts, repoKey); err != nil {
				run.fail("index_unreadable", "", "", err.Error())
				members = nil
			}
		}
		physicalOK = run.physical(checkouts, q.RecordRoots, catalogIndex, members, rows)
		if !indexOK && !run.fileIndexReady {
			env.Coverage.Limitations = append(env.Coverage.Limitations, "no catalog: every job folder in scope was opened to find active ones")
		}
	default:
		physicalOK = run.physical(checkouts, q.RecordRoots, nil, nil, rows)
		if indexOK {
			for id, r := range indexed {
				if _, found := rows[id]; !found {
					row := run.indexRow(r, true)
					row.RecordDirReason = "no folder found in the requested stores"
					rows[id] = row
				}
			}
		}
	}
	env.Coverage.PhysicalComplete = physicalOK && len(env.Coverage.Inaccessible) == 0
	if q.Snapshot && indexOK {
		env.Coverage.Complete = true
	} else {
		env.Coverage.Complete = env.Coverage.PhysicalComplete
	}
	if again, err := jobs.CurrentSelection(); err != nil || again.Generation != sel.Generation || again.Protocol != sel.Protocol {
		env.Coverage.Complete = false
		env.Coverage.Limitations = append(env.Coverage.Limitations, "the job store's protocol changed during the query: retry")
	}

	for _, row := range rows {
		if !run.keep(row) {
			continue
		}
		env.Rows = append(env.Rows, row)
	}
	sessionOnly := q.Session != "" && len(checkouts) == 0 && len(q.RecordRoots) == 0
	sort.Slice(env.Rows, func(i, j int) bool {
		a, b := env.Rows[i], env.Rows[j]
		if !a.StartedAt.Equal(b.StartedAt) {
			if sessionOnly {
				return a.StartedAt.Before(b.StartedAt)
			}
			return a.StartedAt.After(b.StartedAt)
		}
		if a.JobID != b.JobID {
			return a.JobID < b.JobID
		}
		return a.CWD < b.CWD
	})
	sort.Slice(env.Errors, func(i, j int) bool {
		return env.Errors[i].Scope+env.Errors[i].ID < env.Errors[j].Scope+env.Errors[j].ID
	})
	return env, nil
}

func (r *queryRun) readIndex(sel jobs.Selection, checkouts []string, repo string) ([]jobs.CatalogRow, error) {
	cq := jobs.CatalogQuery{Checkouts: checkouts, Repo: repo, Session: r.q.Session, Since: r.q.Since}
	if r.q.Active {
		cq.Active = true
	}
	if len(checkouts) == 0 && repo == "" && r.q.Session == "" {
		// Record roots alone: their IDs are joined physically.
		return nil, nil
	}
	rows, err := jobs.QueryCatalog(sel, cq)
	r.count("index_rows", len(rows))
	return rows, err
}

// keep applies the session, active and time filters a source could not.
func (r *queryRun) keep(row QueryRow) bool {
	q := r.q
	if q.Session != "" && row.AgentSession != q.Session && row.Source != "index" {
		return false
	}
	active := rowActive(row)
	if q.Active && !active {
		return false
	}
	if q.Since != nil && !active {
		end := row.FinishedAt
		if end == nil {
			end = row.LastEventAt
		}
		if end == nil && !row.StartedAt.IsZero() {
			end = &row.StartedAt
		}
		if end != nil && end.Before(*q.Since) {
			return false
		}
	}
	return true
}

func rowActive(row QueryRow) bool {
	switch {
	case row.Status == result.StatusRunning, row.Status == result.StatusUnreadable, row.Busy, row.StaleLock:
		return true
	case row.TurnEnd == jobs.TurnSuspended && row.ResumedBy == "":
		return true
	case !isTerminalResultStatus(row.Status):
		return true
	}
	return false
}

// indexRow is a catalog row as a listing row. probe checks a running
// candidate's identity and, on loss, the record's atomic facts and archive.
func (r *queryRun) indexRow(c jobs.CatalogRow, probe bool) QueryRow {
	e := c.IndexedJob()
	row := QueryRow{JobStatus: indexedJobStatus(e), Checkout: c.Checkout, Source: "index", IndexedAt: &c.IndexedAt, ObservedAt: c.ObservedAt}
	row.IndexedOnly, row.IndexWarning = false, ""
	row.TurnEnd = c.Turn
	if c.Turn == jobs.TurnSuspended {
		row.ResumedBy = c.NextID
	}
	if c.Payload.Messages != nil {
		row.MessageStats = *c.Payload.Messages
	}
	row.LastMessage = c.Payload.LastMessage
	row.LastEventAt = c.LastEventAt
	if c.RecordDir != "" {
		dir := c.RecordDir
		row.RecordDir = &dir
	} else {
		row.RecordDirReason = "no folder recorded"
	}
	if c.Status == jobs.StatusRunning && probe {
		r.count("candidates_checked", 1)
		row.Worker = string(jobs.ProbeWorker(c.Worker))
		if row.Worker == string(jobs.WorkerLost) || row.Worker == string(jobs.WorkerNoIdentity) {
			row.Worker = r.explainLoss(c, row.Worker)
		}
		r.count("worker_"+row.Worker, 1)
		if r.q.Progress && c.RecordDir != "" {
			// The bounded agent.log tail (8 KiB) on the active set only.
			r.count("progress_reads", 1)
			if p, err := jobs.ReadProgress(filepath.Join(c.RecordDir, "agent.log")); err == nil && p.At != nil {
				if row.LastEventAt == nil || p.At.After(*row.LastEventAt) {
					r.count("stale_progress_corrected", 1)
					row.LastEventAt, row.LastMessage = p.At, p.LastMessage
				}
			}
		}
	}
	return row
}

// explainLoss checks, read-only, whether a lost-looking candidate changed
// worker, already holds a terminal result or vanished with its archive.
func (r *queryRun) explainLoss(c jobs.CatalogRow, observed string) string {
	if c.RecordDir != "" {
		job, err := os.ReadFile(filepath.Join(c.RecordDir, "job.json"))
		if errors.Is(err, fs.ErrNotExist) {
			return r.archived(c, observed)
		}
		if err != nil {
			return string(jobs.WorkerUnknown)
		}
		var rec jobs.Job
		if json.Unmarshal(job, &rec) != nil || rec.ID != c.ID {
			return string(jobs.WorkerUnknown)
		}
		if jobs.IsTerminalStatus(rec.Status) {
			return "terminal_unpublished"
		}
		if data, err := os.ReadFile(filepath.Join(c.RecordDir, "result.json")); err == nil {
			var res result.Result
			if json.Unmarshal(data, &res) == nil && isTerminalResultStatus(res.Status) {
				return "terminal_unpublished"
			}
		}
		if rec.Worker != nil && (c.Worker == nil || *rec.Worker != *c.Worker) {
			if w := jobs.ProbeWorker(rec.Worker); w != jobs.WorkerLost {
				return string(w)
			}
		}
		if observed == string(jobs.WorkerNoIdentity) {
			return "starting"
		}
		return string(jobs.WorkerLost)
	}
	return r.archived(c, observed)
}

func (r *queryRun) archived(c jobs.CatalogRow, observed string) string {
	data, err := jobs.ReadArchivedResult(c.ID)
	if err != nil {
		return string(jobs.WorkerUnknown)
	}
	if data != nil {
		var res result.Result
		if json.Unmarshal(data, &res) == nil && res.Metadata.JobID == c.ID && sameJobDirectory(res.Metadata.CWD, c.CWD) {
			return "terminal_unpublished"
		}
	}
	if observed == string(jobs.WorkerNoIdentity) {
		return "abandoned_start"
	}
	return string(jobs.WorkerLost)
}

// physical enumerates the requested stores. With an index, a settled indexed
// name is counted and left unopened; everything else is inspected.
func (r *queryRun) physical(checkouts, recordRoots []string, index map[string]jobs.CatalogRow, members map[string]bool, rows map[string]QueryRow) bool {
	type target struct{ dir, cwd, root string }
	var targets []target
	complete := true
	seenRoots := map[string]bool{}
	visit := func(root, cwd string) {
		if seenRoots[root] {
			return
		}
		seenRoots[root] = true
		entries, err := os.ReadDir(root)
		if errors.Is(err, fs.ErrNotExist) {
			return
		}
		if err != nil {
			complete = false
			r.env.Coverage.Inaccessible = append(r.env.Coverage.Inaccessible, root)
			r.fail("unreadable_store", root, "", err.Error())
			return
		}
		r.env.Coverage.Examined = append(r.env.Coverage.Examined, root)
		for _, e := range entries {
			id := e.Name()
			if jobs.ValidateID(id) != nil {
				continue
			}
			r.count("names", 1)
			if e.Type()&os.ModeSymlink != 0 {
				r.fail("symlink", root, id, "a symlinked job entry is listed by its name only")
				continue
			}
			if !e.IsDir() {
				continue
			}
			if active, ok := members[id]; ok && !active {
				r.count("settled_unopened", 1)
				continue
			}
			if members == nil && r.q.Live && r.q.Active && r.fileIndexReady {
				if _, isRunning := r.runningCandidates[id]; !isRunning && !r.parkedCandidates[id] {
					if entry, found, err := jobs.ReadIndexedJob(id); err == nil && found && jobs.IsTerminalStatus(entry.Status) {
						r.count("settled_unopened", 1)
						continue
					}
				}
			}
			targets = append(targets, target{dir: filepath.Join(root, id), cwd: cwd, root: root})
		}
	}
	for _, ck := range checkouts {
		roots := jobs.StoreRoots(ck)
		if len(roots) == 0 {
			r.env.Coverage.Missing = append(r.env.Coverage.Missing, ck)
		}
		for _, root := range roots {
			visit(root, ck)
		}
	}
	for _, root := range recordRoots {
		visit(root, "")
	}
	results := make([]QueryRow, len(targets))
	found := make([]bool, len(targets))
	var wg sync.WaitGroup
	next := make(chan int)
	workers := listWorkerCount(len(targets))
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range next {
				results[i], found[i] = r.observe(targets[i].dir)
			}
		}()
	}
	for i := range targets {
		next <- i
	}
	close(next)
	wg.Wait()
	for i, row := range results {
		if !found[i] {
			continue
		}
		if prior, ok := rows[row.JobID]; ok && prior.Source != "index" {
			r.fail("duplicate_id", targets[i].root, row.JobID, "the same job ID is recorded in two stores: "+*prior.RecordDir+" and "+targets[i].dir)
			continue
		}
		rows[row.JobID] = row
	}
	if index != nil {
		// Active index candidates whose folder no requested store holds.
		for id, c := range index {
			if _, ok := rows[id]; ok || !catalogActive(c) {
				continue
			}
			row := r.indexRow(c, true)
			if c.RecordDir != "" {
				if _, err := os.Stat(c.RecordDir); err == nil {
					// Its folder lies outside the requested stores.
					if again, ok := r.observe(c.RecordDir); ok {
						row = again
					}
				}
			}
			rows[id] = row
		}
	} else if r.q.Live && len(r.runningCandidates) > 0 && len(checkouts) > 0 {
		for id, entry := range r.runningCandidates {
			if _, ok := rows[id]; ok {
				continue
			}
			if !entryInCheckouts(entry.CWD, checkouts) {
				continue
			}
			if r.q.Session != "" && entry.AgentSession != r.q.Session {
				continue
			}
			if _, err := jobs.NewStore(entry.CWD).Load(id); errors.Is(err, fs.ErrNotExist) {
				writeBackGoneRunning(entry)
			}
		}
	}
	return complete
}

func entryInCheckouts(cwd string, checkouts []string) bool {
	for _, ck := range checkouts {
		if sameJobDirectory(cwd, ck) {
			return true
		}
	}
	return false
}

func writeBackSettled(job jobs.Job, rawResult []byte) {
	var entry jobs.IndexedJob
	if len(rawResult) > 0 {
		var res result.Result
		if json.Unmarshal(rawResult, &res) == nil && isTerminalResultStatus(res.Status) {
			entry = indexedEntryFromResult(res)
			entry.Worker = job.Worker
			entry.Status = job.Status
			_, _ = jobs.WriteIndexedJob(entry)
			return
		}
	}
	_, _ = jobs.WriteIndexedJob(jobs.JobIndexEntry(job))
}

func writeBackGoneRunning(entry jobs.IndexedJob) {
	if data, err := jobs.ReadArchivedResult(entry.ID); err == nil && len(data) > 0 {
		var res result.Result
		if json.Unmarshal(data, &res) == nil && res.Metadata.JobID == entry.ID && isTerminalResultStatus(res.Status) {
			_, _ = jobs.WriteIndexedJob(indexedEntryFromResult(res))
			return
		}
	}
	reconciled := reconcileIndexedWorker(entry, true)
	if jobs.IsTerminalStatus(reconciled.Status) {
		_, _ = jobs.WriteIndexedJob(reconciled)
	}
}

func catalogActive(c jobs.CatalogRow) bool {
	return c.Status == jobs.StatusRunning || c.Pending || (c.Turn == jobs.TurnSuspended && c.NextID == "") || !jobs.IsTerminalStatus(c.Status)
}

// observe reads one folder lock-free into a row.
func (r *queryRun) observe(dir string) (QueryRow, bool) {
	r.count("inspected", 1)
	id := filepath.Base(dir)
	recordDir := dir
	// Physical inspection reads current progress; the index's is dated.
	opts := jobs.ObserveOptions{Mailbox: true, Turn: true, Progress: r.q.Progress || r.q.Live}
	obs, err := jobs.ObserveJob(dir, opts)
	if errors.Is(err, fs.ErrNotExist) {
		return QueryRow{}, false
	}
	if err != nil {
		r.fail("unreadable_job", filepath.Dir(dir), id, err.Error())
		return QueryRow{JobStatus: result.JobStatus{Version: version.Version, JobID: id, Status: result.StatusUnreadable, ReadError: err.Error()},
			RecordDir: &recordDir, Source: "record"}, true
	}
	job := obs.Job
	now := time.Now().UTC()
	row := QueryRow{JobStatus: baseJobStatus(JobRequest{CWD: job.CWD, JobID: job.ID}, job), RecordDir: &recordDir, Source: "record", ObservedAt: &now}
	if sc, ok := checkoutOf(job.CWD); ok {
		row.Checkout = sc
	}
	if jobs.IsTerminalStatus(job.Status) {
		finished := job.UpdatedAt
		row.FinishedAt = &finished
	}
	if obs.Result != nil {
		var stored storedResultSummary
		if json.Unmarshal(obs.Result, &stored) == nil {
			row.Summary, row.Failure, row.FailureReason = stored.Summary, stored.Failure, stored.FailureReason
			if stored.Metadata.FinishedAt != nil && jobs.IsTerminalStatus(job.Status) {
				row.FinishedAt = stored.Metadata.FinishedAt
			}
		}
	}
	if obs.Progress != nil {
		row.LastEventAt, row.LastMessage = obs.Progress.At, obs.Progress.LastMessage
	}
	if obs.TurnEnd != nil {
		row.TurnEnd = obs.TurnEnd.Kind
	}
	if obs.Claim != nil || row.TurnEnd == jobs.TurnSuspended {
		cont, _ := jobs.FindContinuationWithClaim(job, obs.Claim, r.sessionIndex)
		row.ResumedBy = cont.JobID()
	}
	if obs.Messages != nil {
		row.MessageStats = *obs.Messages
	}
	if job.Status == jobs.StatusRunning {
		row.Worker = string(jobs.ProbeWorker(job.Worker))
		if row.Worker == string(jobs.WorkerNoIdentity) {
			row.Worker = "starting"
			if _, err := os.Stat(filepath.Join(dir, "pid")); err == nil {
				// A legacy PID without identity is ambiguous: it cannot
				// prove its worker alive or a reused PID dead.
				row.Worker = string(jobs.WorkerUnknown)
			}
		} else if row.Worker == string(jobs.WorkerLost) && obs.Result != nil {
			row.Worker = "terminal_unpublished"
		}
		r.count("worker_"+row.Worker, 1)
	}
	if obs.StaleOwner {
		row.StaleLock = true
		row.RepairCommand = "peeragent catalog repair " + job.ID
		r.fail("stale_lock", filepath.Dir(dir), job.ID, "a dead process left the job's lock: "+row.RepairCommand)
	} else if obs.Busy {
		row.Busy = true
		r.fail("busy", filepath.Dir(dir), job.ID, "a writer changed the job while it was read; mailbox, claim and turn are unresolved")
	}
	if len(obs.Partial) > 0 {
		row.ReadError = strings.Join(obs.Partial, "; ")
	}
	if r.q.Live && !obs.Busy && !obs.StaleOwner && jobs.IsTerminalStatus(job.Status) {
		if _, wasRunning := r.runningCandidates[job.ID]; wasRunning {
			writeBackSettled(job, obs.Result)
		}
	}
	return row, true
}

// sessionIndex caches read-only SessionIndex reads across rows in one query.
func (r *queryRun) sessionIndex(session string) ([]jobs.JobRef, error) {
	r.mu.Lock()
	if r.sessions == nil {
		r.sessions = map[string][]jobs.JobRef{}
	}
	refs, ok := r.sessions[session]
	r.mu.Unlock()
	if !ok {
		refs, _, _ = jobs.SessionIndex(session)
		r.mu.Lock()
		r.sessions[session] = refs
		r.mu.Unlock()
	}
	return refs, nil
}

var checkoutCache sync.Map

func checkoutOf(cwd string) (string, bool) {
	if v, ok := checkoutCache.Load(cwd); ok {
		return v.(string), true
	}
	rs, ok, _ := jobs.ResolveRepoTop(cwd)
	if !ok {
		rs = filepath.Clean(cwd)
	}
	checkoutCache.Store(cwd, rs)
	return rs, true
}

func uniqueStrings(in []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(in))
	for _, s := range in {
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}

// FormatQueryText is the text form: the rows table, then the coverage line.
func FormatQueryText(env QueryEnvelope) string {
	statuses := make([]result.JobStatus, 0, len(env.Rows))
	for _, row := range env.Rows {
		st := row.JobStatus
		if row.Worker != "" && row.Worker != string(jobs.WorkerAlive) {
			st.LookupWarning = strings.TrimSpace(st.LookupWarning + " worker " + row.Worker)
		}
		statuses = append(statuses, st)
	}
	var b strings.Builder
	b.WriteString(result.FormatJobStatuses(statuses))
	b.WriteString(CoverageLine(env))
	b.WriteString("\n")
	return b.String()
}

// CoverageLine is the one-line scope and coverage summary.
func CoverageLine(env QueryEnvelope) string {
	parts := []string{fmt.Sprintf("source %s (%s protocol) at %s", env.Source, env.Protocol, env.ObservedAt.Format(time.RFC3339))}
	parts = append(parts, fmt.Sprintf("%d checkout(s), %d store(s) examined", len(env.Scope.Checkouts), len(env.Coverage.Examined)))
	if !env.Coverage.Complete {
		parts = append(parts, "INCOMPLETE")
	}
	for _, l := range env.Coverage.Limitations {
		parts = append(parts, l)
	}
	if n := len(env.Errors); n > 0 {
		parts = append(parts, fmt.Sprintf("%d error(s)", n))
	}
	return "peeragent: " + strings.Join(parts, "; ")
}
