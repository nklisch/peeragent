package jobs

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// The importer builds a catalog from a file-protocol root's sources, once:
// physical records first, then retained archives, then compact metadata and
// path-only entries. It reads the store and writes only the new catalog, so a
// preview against a live root is read-only with respect to it. Serving code
// never imports.

// ImportReport counts what an import found and could not place.
type ImportReport struct {
	Rows            int               `json:"rows"`
	BySource        map[string]int    `json:"by_source"`
	Running         int               `json:"running"`
	RunningGone     int               `json:"running_worker_gone"`
	RunningUnknown  int               `json:"running_worker_unknown"`
	RunningNoFolder int               `json:"running_without_folder_or_archive"`
	Aliases         int               `json:"session_aliases"`
	SessionLinks    int               `json:"session_links"`
	SessionsUnnamed int               `json:"session_folders_unresolved"`
	Checkouts       int               `json:"checkout_links"`
	CheckoutsUnkey  int               `json:"checkout_links_unresolved"`
	Parked          int               `json:"parked"`
	Archives        int               `json:"archives"`
	Folders         int               `json:"record_folders"`
	Unassigned      int               `json:"rows_without_repository"`
	Expired         int               `json:"expired_entries_skipped"`
	Problems        []string          `json:"problems,omitempty"`
	Phases          map[string]string `json:"phases"`
}

func (r *ImportReport) problem(format string, args ...any) {
	if len(r.Problems) < 200 {
		r.Problems = append(r.Problems, fmt.Sprintf(format, args...))
	}
}

// ImportCatalog builds a new catalog at dest from the file sources under
// root. dest must not exist. A rebuild passes the current catalog as seed:
// its compact rows, aliases, links and parked turns stand in for the retired
// legacy indexes, and surviving folders and archives still win.
func ImportCatalog(root, dest string, seed *Catalog) (ImportReport, error) {
	rep := ImportReport{BySource: map[string]int{}, Phases: map[string]string{}}
	phase := func(name string, start time.Time) {
		rep.Phases[name] = time.Since(start).Round(time.Millisecond).String()
	}
	start := time.Now()
	rows := map[string]*CatalogRow{}
	now := time.Now().UTC()
	index := filepath.Join(root, "index")

	// Compact metadata and path-only entries, with their own index ages.
	compactAt := map[string]time.Time{}
	pathOnly := map[string]string{} // hash -> cwd
	// Entries past the compact retention are absent to every legacy reader
	// (readJobIndexFile, ReadArchivedResult): they are not imported.
	retainedSince := now.Add(-resultRetention)
	if err := eachIndexFile(filepath.Join(index, "jobs"), func(name string, data []byte, mod time.Time) {
		if mod.Before(retainedSince) {
			rep.Expired++
			return
		}
		entry, err := decodeJobIndex(data)
		if err != nil {
			rep.problem("index/jobs/%s: %v", name, err)
			return
		}
		if entry.ID == "" {
			if cwd := strings.TrimSpace(entry.CWD); filepath.IsAbs(cwd) {
				pathOnly[name] = cwd
			}
			return
		}
		if sha256Hex(entry.ID) != name {
			rep.problem("index/jobs/%s: names job %s under another hash", name, entry.ID)
			return
		}
		row := rowFromIndexed(entry, "compact", mod.UTC())
		rows[entry.ID] = &row
		compactAt[entry.ID] = mod.UTC()
	}); err != nil {
		return rep, err
	}
	var seeded catalogSeed
	if seed != nil {
		var err error
		if seeded, err = readSeed(seed); err != nil {
			return rep, fmt.Errorf("read current catalog: %w", err)
		}
		for i := range seeded.rows {
			r := seeded.rows[i]
			rows[r.ID] = &r
			compactAt[r.ID] = r.IndexedAt
		}
	}
	phase("compact", start)

	// Physical records: every directory the sources name, durable buckets,
	// Git-admin and local roots, and the checkouts of linked worktrees.
	start = time.Now()
	dirs := map[string]bool{}
	for _, r := range rows {
		dirs[r.CWD] = true
	}
	for _, cwd := range pathOnly {
		dirs[cwd] = true
	}
	checkouts := map[string]string{} // checkout -> repo key
	worktrees := filepath.Join(root, "records", "worktrees")
	if repos, err := os.ReadDir(worktrees); err == nil {
		for _, repo := range repos {
			if !repo.IsDir() || !indexFileName(repo.Name()) {
				continue
			}
			_ = eachIndexFile(filepath.Join(worktrees, repo.Name()), func(name string, data []byte, _ time.Time) {
				dir := string(data)
				if !filepath.IsAbs(dir) || checkoutKey(dir) != name {
					rep.CheckoutsUnkey++
					rep.problem("records/worktrees/%s/%s: path does not match its key", repo.Name(), name)
					return
				}
				checkouts[dir] = repo.Name()
				dirs[dir] = true
			})
		}
	}
	for dir, key := range seeded.checkouts {
		checkouts[dir] = key
		dirs[dir] = true
	}
	records := filepath.Join(root, "records")
	var bucketRoots []string
	if buckets, err := os.ReadDir(records); err == nil {
		for _, b := range buckets {
			if b.IsDir() && indexFileName(b.Name()) {
				bucketRoots = append(bucketRoots, filepath.Join(records, b.Name(), ".peeragent", "jobs"))
			}
		}
	}
	seenRoots := map[string]bool{}
	visitRoot := func(jobsRoot string) {
		if jobsRoot == "" || seenRoots[jobsRoot] {
			return
		}
		seenRoots[jobsRoot] = true
		entries, err := os.ReadDir(jobsRoot)
		if errors.Is(err, fs.ErrNotExist) {
			return
		}
		if err != nil {
			rep.problem("%s: %v", jobsRoot, err)
			return
		}
		for _, e := range entries {
			id := e.Name()
			if ValidateID(id) != nil || !e.IsDir() {
				continue
			}
			dir := filepath.Join(jobsRoot, id)
			job, err := loadJobFile(dir)
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil || job.ID != id {
				rep.problem("%s: unreadable record: %v", dir, err)
				prior := rows[id]
				if prior == nil {
					r := CatalogRow{ID: id, CWD: dir, RecordDir: dir, Source: "unreadable", Status: Status("unknown"), IndexedAt: now}
					r.applyExpiry()
					rows[id] = &r
				} else if prior.RecordDir == "" {
					prior.RecordDir = dir
				}
				continue
			}
			rep.Folders++
			row := rowFromJob(job, dir)
			local := Store{Root: jobsRoot, local: true}
			if claim, err := local.ReadResumeClaim(id); err == nil && claim != nil && claim.Failed == "" {
				row.NextID = claim.Job
			}
			// Child-written mailbox files are read again here and dated by
			// this reading; a mailbox mid-write stays unknown (no stats) for
			// the parent's next publication to resample.
			if m, err := local.ObserveMailbox(id); err == nil {
				stats := m.Stats()
				at := now
				row.Payload.Messages, row.Payload.MessagesAt = &stats, &at
			}
			row.IndexedAt = now
			if at, ok := compactAt[id]; ok {
				row.IndexedAt = at
			} else if info, err := os.Stat(filepath.Join(dir, "job.json")); err == nil {
				row.IndexedAt = info.ModTime().UTC()
			}
			if prior := rows[id]; prior != nil {
				// Physical evidence wins; the compact entry adds what the
				// record lacks (a summary written after removal, for one).
				row = mergeImported(row, *prior)
			}
			row.applyExpiry()
			rows[id] = &row
		}
	}
	for dir := range dirs {
		st := NewStore(dir)
		for _, r := range st.roots() {
			visitRoot(r)
		}
	}
	for _, r := range bucketRoots {
		visitRoot(r)
	}
	// Path-only entries name their job only by hash: match it among the
	// folder's jobs.
	for name, cwd := range pathOnly {
		found := false
		for id, r := range rows {
			if sha256Hex(id) == name {
				found = true
				if r.CWD == "" {
					r.CWD = cwd
				}
				break
			}
		}
		if !found {
			rep.problem("index/jobs/%s: path-only entry for %s names no job found there", name, cwd)
		}
	}
	phase("records", start)

	// Retained archives: history whose folder and compact entry are gone.
	start = time.Now()
	archived := map[string]time.Time{}
	for id, at := range seeded.archived {
		if _, err := os.Lstat(filepath.Join(index, "results", sha256Hex(id))); err == nil {
			archived[id] = at
		}
	}
	if err := eachIndexFile(filepath.Join(index, "results"), func(name string, data []byte, mod time.Time) {
		if mod.Before(retainedSince) {
			rep.Expired++
			return
		}
		var res archivedResult
		if err := json.Unmarshal(data, &res); err != nil || ValidateID(res.Metadata.JobID) != nil {
			rep.problem("index/results/%s: unreadable archive", name)
			return
		}
		id := res.Metadata.JobID
		if sha256Hex(id) != name {
			rep.problem("index/results/%s: archive of %s under another hash", name, id)
			return
		}
		archived[id] = mod.UTC()
		rep.Archives++
		if rows[id] != nil {
			r := rows[id]
			if r.Payload.Summary == "" {
				r.Payload.Summary = compactSummary(res.Summary)
			}
			return
		}
		row := rowFromArchive(res, mod.UTC())
		rows[id] = &row
	}); err != nil {
		return rep, err
	}
	phase("archives", start)

	// Session aliases, session membership, parked turns, running markers.
	start = time.Now()
	type alias struct {
		key, cwd string
		at       time.Time
	}
	var aliases []alias
	_ = eachIndexFile(filepath.Join(index, "sessions"), func(name string, data []byte, mod time.Time) {
		cwd := strings.TrimSpace(string(data))
		if !filepath.IsAbs(cwd) {
			rep.problem("index/sessions/%s: not an absolute directory", name)
			return
		}
		aliases = append(aliases, alias{key: name, cwd: cwd, at: mod.UTC()})
	})
	for _, a := range seeded.aliases {
		aliases = append(aliases, alias{key: a.key, cwd: a.cwd, at: a.at})
	}
	bySessionHash := map[string]string{}
	aliasNames := map[string][2]string{}
	for id, r := range rows {
		_ = id
		if r.Session != "" {
			bySessionHash[sha256Hex(r.Session)] = r.Session
			if r.Agent != "" {
				aliasNames[sessionAliasKey(r.Agent, r.Session)] = [2]string{r.Agent, r.Session}
			}
		}
	}
	type link struct{ session, id, cwd string }
	var links []link
	complete := map[string]bool{}
	sessionsDir := filepath.Join(index, "session-jobs")
	if folders, err := os.ReadDir(sessionsDir); err == nil {
		for _, f := range folders {
			if !f.IsDir() || !indexFileName(f.Name()) {
				continue
			}
			files, err := os.ReadDir(filepath.Join(sessionsDir, f.Name()))
			if err != nil {
				rep.problem("index/session-jobs/%s: %v", f.Name(), err)
				continue
			}
			session := bySessionHash[f.Name()]
			for _, e := range files {
				if e.Name() == sessionIndexComplete {
					if session != "" {
						complete[session] = true
					}
					continue
				}
				if ValidateID(e.Name()) != nil {
					continue
				}
				data, err := ReadFile(filepath.Join(sessionsDir, f.Name(), e.Name()))
				if err != nil {
					continue
				}
				s := session
				if s == "" {
					if r := rows[e.Name()]; r != nil && r.Session != "" && sha256Hex(r.Session) == f.Name() {
						s = r.Session
					}
				}
				if s == "" {
					// Only the session's hash is known: keep the link under
					// it, so a query by the session still finds it.
					rep.SessionsUnnamed++
					s = "#" + f.Name()
				}
				links = append(links, link{session: s, id: e.Name(), cwd: strings.TrimSpace(string(data))})
			}
		}
	}
	for _, l := range seeded.links {
		links = append(links, link{session: l[0], id: l[1], cwd: l[2]})
	}
	for _, sname := range seeded.complete {
		complete[sname] = true
	}
	parked := append([]JobRef(nil), seeded.parked...)
	_ = eachIndexFileNamed(filepath.Join(index, "parked"), func(name string) bool { return ValidateID(name) == nil }, func(name string, data []byte, _ time.Time) {
		if cwd := strings.TrimSpace(string(data)); filepath.IsAbs(cwd) {
			parked = append(parked, JobRef{ID: name, CWD: cwd})
		}
	})
	phase("aliases", start)

	// Scope columns: checkout and repository by Git, with removed linked
	// checkouts assigned through their recorded link.
	start = time.Now()
	for _, r := range rows {
		if r.CWD == "" {
			continue
		}
		if _, err := os.Stat(r.CWD); err == nil {
			sc := resolveScope(r.CWD)
			r.Checkout, r.Repo = sc.checkout, sc.repo
		} else {
			r.Checkout = filepath.Clean(r.CWD)
			for dir := filepath.Clean(r.CWD); ; dir = filepath.Dir(dir) {
				if _, ok := checkouts[dir]; ok {
					r.Checkout = dir
					break
				}
				if dir == filepath.Dir(dir) {
					break
				}
			}
		}
		if r.Repo == "" && checkouts[r.Checkout] == "" {
			rep.Unassigned++
		}
		if r.Status == StatusRunning {
			rep.Running++
			switch {
			case r.Worker == nil:
				rep.RunningUnknown++
			case r.Worker.Gone():
				rep.RunningGone++
			}
			if r.RecordDir == "" && archived[r.ID].IsZero() {
				rep.RunningNoFolder++
			}
		}
	}
	phase("scope", start)

	// Successors: a resume names the turn it resumes; any other suspended
	// turn is continued by the earliest later job of its session.
	start = time.Now()
	bySession := map[string][]*CatalogRow{}
	for _, r := range rows {
		if r.Claim != "" {
			if prior := rows[r.Claim]; prior != nil && prior.NextID == "" {
				prior.NextID = r.ID
			}
		}
		if r.Session != "" && r.CreatedAt != nil {
			bySession[r.Session] = append(bySession[r.Session], r)
		}
	}
	for _, list := range bySession {
		sort.Slice(list, func(i, j int) bool {
			if !list[i].CreatedAt.Equal(*list[j].CreatedAt) {
				return list[i].CreatedAt.Before(*list[j].CreatedAt)
			}
			return list[i].ID < list[j].ID
		})
		for i, r := range list {
			if r.Turn == TurnSuspended && r.NextID == "" && i+1 < len(list) {
				r.NextID = list[i+1].ID
			}
		}
	}
	phase("successors", start)

	start = time.Now()
	c, err := InitCatalog(dest)
	if err != nil {
		return rep, err
	}
	defer c.Close()
	ids := make([]string, 0, len(rows))
	for id := range rows {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	err = c.Write(func(tx *sql.Tx) error {
		for _, id := range ids {
			r := rows[id]
			if r.CWD == "" {
				r.CWD = r.RecordDir
			}
			if err := putRow(tx, *r); err != nil {
				return fmt.Errorf("import job %s: %w", id, err)
			}
			rep.BySource[r.Source]++
		}
		for id, at := range archived {
			if _, err := tx.Exec(`INSERT OR REPLACE INTO archive(id, archived_ns) VALUES (?,?)`, id, at.UnixNano()); err != nil {
				return err
			}
		}
		for _, a := range aliases {
			names := aliasNames[a.key]
			if _, err := tx.Exec(`INSERT OR REPLACE INTO session_alias(key, agent, session, cwd, at_ns) VALUES (?,?,?,?,?)`,
				a.key, strOrNil(names[0]), strOrNil(names[1]), a.cwd, a.at.UnixNano()); err != nil {
				return err
			}
			rep.Aliases++
		}
		for _, l := range links {
			if _, err := tx.Exec(`INSERT OR REPLACE INTO session_jobs(session, id, cwd) VALUES (?,?,?)`, l.session, l.id, l.cwd); err != nil {
				return err
			}
			rep.SessionLinks++
		}
		// A session's membership is complete in the catalog when every job
		// that names it is linked: add the rows' own sessions too.
		for _, id := range ids {
			r := rows[id]
			if r.Session == "" {
				continue
			}
			if _, err := tx.Exec(`INSERT OR IGNORE INTO session_jobs(session, id, cwd) VALUES (?,?,?)`, r.Session, r.ID, r.CWD); err != nil {
				return err
			}
		}
		for s := range complete {
			if _, err := tx.Exec(`INSERT OR IGNORE INTO session_complete(session) VALUES (?)`, s); err != nil {
				return err
			}
		}
		for dir, key := range checkouts {
			if _, err := tx.Exec(`INSERT OR REPLACE INTO checkouts(path, repo) VALUES (?,?)`, dir, key); err != nil {
				return err
			}
			rep.Checkouts++
		}
		for _, p := range parked {
			if _, err := tx.Exec(`INSERT OR REPLACE INTO parked(id, cwd) VALUES (?,?)`, p.ID, p.CWD); err != nil {
				return err
			}
			rep.Parked++
		}
		_, err := tx.Exec(`INSERT OR REPLACE INTO meta(key, value) VALUES ('imported_at', ?)`, now.Format(time.RFC3339Nano))
		return err
	})
	rep.Rows = len(ids)
	phase("write", start)
	if err != nil {
		return rep, err
	}
	// Fold the import into the database file so the first reader does not
	// replay a WAL the size of the catalog.
	start = time.Now()
	if _, err := c.conn.ExecContext(context.Background(), "PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
		return rep, fmt.Errorf("checkpoint the import: %w", err)
	}
	phase("checkpoint", start)
	return rep, nil
}

// archivedResult is the part of an archived result the importer reads. The
// application owns the full encoding.
type archivedResult struct {
	Status        string `json:"status"`
	Summary       string `json:"summary"`
	Failure       string `json:"failure"`
	FailureReason string `json:"failure_reason"`
	Metadata      struct {
		JobID          string     `json:"job_id"`
		CWD            string     `json:"cwd"`
		Agent          string     `json:"agent"`
		Model          string     `json:"model"`
		Effort         string     `json:"effort"`
		Access         string     `json:"access"`
		AgentSession   string     `json:"agent_session"`
		Account        string     `json:"account"`
		SessionAccount string     `json:"session_account"`
		ExitCode       int        `json:"exit_code"`
		StopReason     string     `json:"stop_reason"`
		StopMessage    string     `json:"stop_message"`
		StartedAt      *time.Time `json:"started_at"`
		FinishedAt     *time.Time `json:"finished_at"`
	} `json:"metadata"`
	TurnEnd *TurnEnd `json:"turn_end"`
}

// archiveStatus maps a result status to the job status the application
// maps it to (app.JobStatusFromResult).
func archiveStatus(s string) Status {
	switch s {
	case "success":
		return StatusComplete
	case "running":
		return StatusRunning
	case "":
		return Status("unknown")
	}
	return Status(s)
}

func rowFromArchive(res archivedResult, mod time.Time) CatalogRow {
	m := res.Metadata
	r := CatalogRow{ID: m.JobID, CWD: m.CWD, Source: "archive", Agent: m.Agent, Session: m.AgentSession,
		Account: m.Account, SessionAccount: m.SessionAccount, Status: archiveStatus(res.Status), IndexedAt: mod,
		CreatedAt: m.StartedAt, FinishedAt: m.FinishedAt,
		Payload: CatalogPayload{Model: m.Model, Effort: m.Effort, Access: m.Access, Summary: compactSummary(res.Summary),
			Failure: res.Failure, FailureReason: res.FailureReason, ExitCode: m.ExitCode, StopReason: m.StopReason, StopMessage: m.StopMessage}}
	if r.CreatedAt == nil {
		if t, err := time.Parse("20060102T150405Z", strings.SplitN(m.JobID, "-", 2)[0]); err == nil {
			r.CreatedAt = &t
		}
	}
	if r.FinishedAt == nil && IsTerminalStatus(r.Status) {
		r.FinishedAt = &mod
	}
	if res.TurnEnd != nil {
		r.Turn = res.TurnEnd.Kind
	}
	r.applyExpiry()
	return r
}

// rowFromJob is a physical record's observation. The launcher channel file is
// never read: it can hold a messaging token.
func rowFromJob(job Job, dir string) CatalogRow {
	created := job.CreatedAt.UTC()
	r := CatalogRow{ID: job.ID, CWD: job.CWD, RecordDir: dir, Source: "record", Agent: job.Spec.Agent,
		Session: job.Session(), Account: job.Account, SessionAccount: job.SessionAccount, Status: job.Status,
		Worker: job.Worker, CreatedAt: &created,
		Payload: CatalogPayload{Model: job.Spec.Model, Effort: job.Spec.Effort, Access: job.Spec.Access}}
	if job.CreatedAt.IsZero() {
		r.CreatedAt = nil
	}
	if IsTerminalStatus(job.Status) {
		updated := job.UpdatedAt.UTC()
		r.FinishedAt = &updated
		if ownedRecord(dir) {
			r.RecordUpdated = &updated
		}
	}
	if job.TurnEnd != nil {
		r.Turn = job.TurnEnd.Kind
	}
	if job.ResumeOf != nil {
		r.Claim = job.ResumeOf.ID
	}
	if r.Status == "" {
		r.Status = Status("unknown")
	}
	return r
}

// mergeImported keeps the record's fields and adds the compact entry's
// terminal details the record does not carry.
func mergeImported(record, compact CatalogRow) CatalogRow {
	if record.Payload.Summary == "" {
		record.Payload.Summary = compact.Payload.Summary
	}
	if record.Payload.Failure == "" {
		record.Payload.Failure, record.Payload.FailureReason = compact.Payload.Failure, compact.Payload.FailureReason
	}
	if record.Payload.StopReason == "" {
		record.Payload.StopReason, record.Payload.StopMessage = compact.Payload.StopReason, compact.Payload.StopMessage
		record.Payload.ExitCode = compact.Payload.ExitCode
	}
	if record.Worker == nil {
		record.Worker = compact.Worker
	}
	return record
}

func loadJobFile(dir string) (Job, error) {
	content, err := ReadFile(filepath.Join(dir, "job.json"))
	if err != nil {
		return Job{}, err
	}
	var job Job
	record := storedJob{jobRecord: (*jobRecord)(&job)}
	if err := json.Unmarshal(content, &record); err != nil {
		return Job{}, err
	}
	return job, nil
}

func eachIndexFile(dir string, visit func(name string, data []byte, mod time.Time)) error {
	return eachIndexFileNamed(dir, indexFileName, visit)
}

func eachIndexFileNamed(dir string, valid func(string) bool, visit func(name string, data []byte, mod time.Time)) error {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, e := range entries {
		if !e.Type().IsRegular() || !valid(e.Name()) {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		data, err := ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			continue
		}
		visit(e.Name(), data, info.ModTime())
	}
	return nil
}

type seedAlias struct {
	key, cwd string
	at       time.Time
}

type catalogSeed struct {
	rows      []CatalogRow
	aliases   []seedAlias
	links     [][3]string
	complete  []string
	checkouts map[string]string
	parked    []JobRef
	archived  map[string]time.Time
}

func readSeed(c *Catalog) (catalogSeed, error) {
	seed := catalogSeed{checkouts: map[string]string{}, archived: map[string]time.Time{}}
	rows, err := c.Query(CatalogQuery{})
	if err != nil {
		return seed, err
	}
	seed.rows = rows
	err = c.Read(func(tx *sql.Tx) error {
		each := func(q string, scan func(*sql.Rows) error) error {
			rs, err := tx.Query(q)
			if err != nil {
				return err
			}
			defer rs.Close()
			for rs.Next() {
				if err := scan(rs); err != nil {
					return err
				}
			}
			return rs.Err()
		}
		if err := each(`SELECT key, cwd, COALESCE(at_ns, 0) FROM session_alias`, func(r *sql.Rows) error {
			var a seedAlias
			var at int64
			if err := r.Scan(&a.key, &a.cwd, &at); err != nil {
				return err
			}
			a.at = time.Unix(0, at).UTC()
			seed.aliases = append(seed.aliases, a)
			return nil
		}); err != nil {
			return err
		}
		if err := each(`SELECT session, id, cwd FROM session_jobs`, func(r *sql.Rows) error {
			var l [3]string
			if err := r.Scan(&l[0], &l[1], &l[2]); err != nil {
				return err
			}
			seed.links = append(seed.links, l)
			return nil
		}); err != nil {
			return err
		}
		if err := each(`SELECT session FROM session_complete`, func(r *sql.Rows) error {
			var s string
			if err := r.Scan(&s); err != nil {
				return err
			}
			seed.complete = append(seed.complete, s)
			return nil
		}); err != nil {
			return err
		}
		if err := each(`SELECT path, repo FROM checkouts`, func(r *sql.Rows) error {
			var p, k string
			if err := r.Scan(&p, &k); err != nil {
				return err
			}
			seed.checkouts[p] = k
			return nil
		}); err != nil {
			return err
		}
		if err := each(`SELECT id, cwd FROM parked`, func(r *sql.Rows) error {
			var ref JobRef
			if err := r.Scan(&ref.ID, &ref.CWD); err != nil {
				return err
			}
			seed.parked = append(seed.parked, ref)
			return nil
		}); err != nil {
			return err
		}
		return each(`SELECT id, archived_ns FROM archive`, func(r *sql.Rows) error {
			var id string
			var at int64
			if err := r.Scan(&id, &at); err != nil {
				return err
			}
			seed.archived[id] = time.Unix(0, at).UTC()
			return nil
		})
	})
	return seed, err
}
