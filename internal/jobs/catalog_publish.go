package jobs

import (
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// publish runs one index publication under the mode guard: the selection read
// under the shared guard decides whether it writes the legacy files or the
// catalog, so activation can never fall between the decision and the write.
func publish(file func() error, catalog func(Selection) error) error {
	return WithMode(func(sel Selection) error {
		if sel.Catalogued() {
			if sel.Unguarded {
				return fmt.Errorf("open job store mode guard: %w", sel.guardErr)
			}
			return catalog(sel)
		}
		return file()
	})
}

// readSelection is the selection an index read follows: this process's held
// one if any, else the root's current one read without the guard.
func readSelection() (Selection, error) {
	if sel, ok := HeldSelection(); ok {
		return sel, nil
	}
	return CurrentSelection()
}

var (
	readHandlesMu sync.Mutex
	readHandles   = map[string]*Catalog{}
)

// catalogReader opens the selected catalog read-only, once per process.
func catalogReader(sel Selection) (*Catalog, error) {
	key := fmt.Sprintf("%s\x00%d", sel.CatalogPath(), sel.Generation)
	readHandlesMu.Lock()
	defer readHandlesMu.Unlock()
	if c := readHandles[key]; c != nil {
		return c, nil
	}
	c, err := OpenCatalogReadOnly(sel.CatalogPath())
	if err != nil {
		return nil, err
	}
	readHandles[key] = c
	return c, nil
}

func closeReadHandles() {
	readHandlesMu.Lock()
	defer readHandlesMu.Unlock()
	for k, c := range readHandles {
		c.Close()
		delete(readHandles, k)
	}
}

// catalogPublishIndexed publishes one compact observation as the legacy
// WriteIndexedJob did, merging owned fields into the stored row.
func catalogPublishIndexed(sel Selection, entry IndexedJob) error {
	c, err := catalogFor(sel, false)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	next := rowFromIndexed(entry, "record", now)
	sc := resolveScope(entry.CWD)
	next.Checkout, next.Repo = sc.checkout, sc.repo
	next.RecordDir = recordDirFor(entry.ID, entry.CWD)
	if IsTerminalStatus(entry.Status) && entry.FinishedAt != nil && ownedRecord(next.RecordDir) {
		next.RecordUpdated = entry.FinishedAt
	}
	return c.Write(func(tx *sql.Tx) error {
		prior, found, err := readRow(tx, entry.ID)
		if err != nil {
			return err
		}
		merged := mergeIndexed(prior, found, next)
		if err := putRow(tx, merged); err != nil {
			return err
		}
		return linkSuccessor(tx, merged)
	})
}

// linkSuccessor records row as the successor of the latest earlier turn of
// its session that suspended with none: a claimed resume and a manual
// continuation both start a later job of the same session.
func linkSuccessor(tx *sql.Tx, row CatalogRow) error {
	if row.Session == "" || row.CreatedAt == nil {
		return nil
	}
	_, err := tx.Exec(`UPDATE jobs SET next_id = ? WHERE id = (SELECT id FROM jobs WHERE session = ? AND id <> ? AND turn = 'suspended'
 AND next_id IS NULL AND created_ns < ? ORDER BY created_ns DESC, id DESC LIMIT 1)`, row.ID, row.Session, row.ID, row.CreatedAt.UnixNano())
	return err
}

// catalogPublishPath records a path-only entry: an ID and where it ran.
func catalogPublishPath(sel Selection, id, cwd string) error {
	c, err := catalogFor(sel, false)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	return c.Write(func(tx *sql.Tx) error {
		_, found, err := readRow(tx, id)
		if err != nil || found {
			return err
		}
		sc := resolveScope(cwd)
		r := CatalogRow{ID: id, CWD: cwd, Checkout: sc.checkout, Repo: sc.repo, Source: "path", Status: Status("unknown"), IndexedAt: now}
		r.applyExpiry()
		return putRow(tx, r)
	})
}

func catalogLookupJob(sel Selection, id string) (string, bool, error) {
	c, err := catalogReader(sel)
	if err != nil {
		return "", false, err
	}
	var cwd string
	err = c.Read(func(tx *sql.Tx) error {
		err := tx.QueryRow("SELECT cwd FROM jobs WHERE id = ?", id).Scan(&cwd)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	})
	return cwd, cwd != "", err
}

func catalogReadIndexed(sel Selection, id string) (IndexedJob, bool, error) {
	row, found, err := CatalogJob(sel, id)
	if err != nil || !found {
		return IndexedJob{}, false, err
	}
	return row.IndexedJob(), true, nil
}

// CatalogJob reads one row by ID.
func CatalogJob(sel Selection, id string) (CatalogRow, bool, error) {
	c, err := catalogReader(sel)
	if err != nil {
		return CatalogRow{}, false, err
	}
	var row CatalogRow
	var found bool
	err = c.Read(func(tx *sql.Tx) error {
		var err error
		row, found, err = readRow(tx, id)
		return err
	})
	return row, found, err
}

// sessionAliasKey is the legacy hash of agent and session, so the alias table
// imports index/sessions one file to one row.
func sessionAliasKey(agent, session string) string { return sha256Hex(agent + "\x00" + session) }

// catalogPublishSessionAlias records where an agent's session ran. A blocking
// call can publish an alias without a job, and an alias can be its only copy:
// it uses the FULL connection.
func catalogPublishSessionAlias(sel Selection, agent, session, cwd string) error {
	c, err := catalogFor(sel, true)
	if err != nil {
		return err
	}
	now := time.Now().UTC().UnixNano()
	return c.Write(func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO session_alias(key, agent, session, cwd, at_ns) VALUES (?,?,?,?,?)
 ON CONFLICT(key) DO UPDATE SET agent=excluded.agent, session=excluded.session, cwd=excluded.cwd, at_ns=excluded.at_ns`,
			sessionAliasKey(agent, session), agent, session, cwd, now)
		return err
	})
}

func catalogLookupSession(sel Selection, agent, session string) (string, error) {
	c, err := catalogReader(sel)
	if err != nil {
		return "", err
	}
	var cwd string
	err = c.Read(func(tx *sql.Tx) error {
		err := tx.QueryRow("SELECT cwd FROM session_alias WHERE key = ?", sessionAliasKey(agent, session)).Scan(&cwd)
		if err == nil {
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		err = tx.QueryRow(`SELECT cwd FROM jobs WHERE agent = ? AND session = ? ORDER BY created_ns DESC, id DESC LIMIT 1`, agent, session).Scan(&cwd)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	})
	return cwd, err
}

func catalogPublishSessionJob(sel Selection, session, id, cwd string) error {
	c, err := catalogFor(sel, false)
	if err != nil {
		return err
	}
	return c.Write(func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO session_jobs(session, id, cwd) VALUES (?,?,?)
 ON CONFLICT(session, id) DO UPDATE SET cwd=excluded.cwd`, session, id, cwd)
		return err
	})
}

func catalogMarkSessionComplete(sel Selection, session string) error {
	c, err := catalogFor(sel, false)
	if err != nil {
		return err
	}
	return c.Write(func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT OR IGNORE INTO session_complete(session) VALUES (?)`, session)
		return err
	})
}

func catalogSessionIndex(sel Selection, session string) ([]JobRef, bool, error) {
	c, err := catalogReader(sel)
	if err != nil {
		return nil, false, err
	}
	var refs []JobRef
	complete := false
	err = c.Read(func(tx *sql.Tx) error {
		rows, err := tx.Query(`SELECT id, cwd FROM session_jobs WHERE session IN (?, ?) ORDER BY id`, session, "#"+sha256Hex(session))
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var ref JobRef
			if err := rows.Scan(&ref.ID, &ref.CWD); err != nil {
				return err
			}
			refs = append(refs, ref)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		var one int
		err = tx.QueryRow(`SELECT 1 FROM session_complete WHERE session = ?`, session).Scan(&one)
		if err == nil {
			complete = true
			return nil
		}
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	})
	return refs, complete, err
}

func catalogLinkCheckout(sel Selection, checkout, repo string) error {
	c, err := catalogFor(sel, false)
	if err != nil {
		return err
	}
	return c.Write(func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO checkouts(path, repo) VALUES (?,?) ON CONFLICT(path) DO UPDATE SET repo=excluded.repo`, checkout, repo)
		return err
	})
}

// CatalogCheckouts lists the checkouts linked to a repository, by the legacy
// key of its Git common directory (checkoutKey).
func CatalogCheckouts(sel Selection, repo string) ([]string, error) {
	c, err := catalogReader(sel)
	if err != nil {
		return nil, err
	}
	var out []string
	err = c.Read(func(tx *sql.Tx) error {
		rows, err := tx.Query(`SELECT path FROM checkouts WHERE repo = ? ORDER BY path`, repo)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var p string
			if err := rows.Scan(&p); err != nil {
				return err
			}
			out = append(out, p)
		}
		return rows.Err()
	})
	return out, err
}

func catalogSetParked(sel Selection, id, cwd string, open bool) error {
	c, err := catalogFor(sel, false)
	if err != nil {
		return err
	}
	return c.Write(func(tx *sql.Tx) error {
		var err error
		if open {
			_, err = tx.Exec(`INSERT INTO parked(id, cwd) VALUES (?,?) ON CONFLICT(id) DO UPDATE SET cwd=excluded.cwd`, id, cwd)
			if err == nil {
				_, err = tx.Exec(`UPDATE jobs SET turn = 'suspended' WHERE id = ?`, id)
			}
		} else {
			_, err = tx.Exec(`DELETE FROM parked WHERE id = ?`, id)
		}
		return err
	})
}

func catalogParked(sel Selection) ([]JobRef, error) {
	c, err := catalogReader(sel)
	if err != nil {
		return nil, err
	}
	var refs []JobRef
	err = c.Read(func(tx *sql.Tx) error {
		rows, err := tx.Query(`SELECT id, cwd FROM parked ORDER BY id`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var ref JobRef
			if err := rows.Scan(&ref.ID, &ref.CWD); err != nil {
				return err
			}
			refs = append(refs, ref)
		}
		return rows.Err()
	})
	return refs, err
}

func catalogPublishArchive(sel Selection, id string, at time.Time) error {
	c, err := catalogFor(sel, false)
	if err != nil {
		return err
	}
	return c.Write(func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO archive(id, archived_ns) VALUES (?,?) ON CONFLICT(id) DO UPDATE SET archived_ns=excluded.archived_ns`, id, at.UTC().UnixNano())
		return err
	})
}

// CatalogQuery selects rows by scope. Empty fields do not restrict.
type CatalogQuery struct {
	IDs       []string
	Checkouts []string
	Repo      string
	Session   string
	Agent     string
	Active    bool
	Running   bool
	// Since keeps terminal rows ending at or after it; active and unresolved
	// rows are kept at any age.
	Since *time.Time
	// RetainedOnly applies the compact retention (30 days, 10,000 newest)
	// the legacy IndexedJobs applied.
	RetainedOnly bool
}

// QueryCatalog reads the selected rows in one read transaction and returns
// copies: the transaction ends before the caller inspects anything.
func QueryCatalog(sel Selection, q CatalogQuery) ([]CatalogRow, error) {
	c, err := catalogReader(sel)
	if err != nil {
		return nil, err
	}
	return c.Query(q)
}

func (c *Catalog) Query(q CatalogQuery) ([]CatalogRow, error) {
	where := []string{}
	var args []any
	in := func(col string, vals []string) {
		if len(vals) == 0 {
			return
		}
		s := col + " IN ("
		for i, v := range vals {
			if i > 0 {
				s += ","
			}
			s += "?"
			args = append(args, v)
		}
		where = append(where, s+")")
	}
	in("id", q.IDs)
	scope := []string{}
	var scopeArgs []any
	if len(q.Checkouts) > 0 {
		s := "checkout IN ("
		for i, v := range q.Checkouts {
			if i > 0 {
				s += ","
			}
			s += "?"
			scopeArgs = append(scopeArgs, v)
		}
		s += ") OR cwd IN ("
		for i, v := range q.Checkouts {
			if i > 0 {
				s += ","
			}
			s += "?"
			scopeArgs = append(scopeArgs, v)
		}
		scope = append(scope, s+")")
	}
	if q.Repo != "" {
		scope = append(scope, "repo = ?")
		scopeArgs = append(scopeArgs, q.Repo)
	}
	if len(scope) > 0 {
		s := "("
		for i, part := range scope {
			if i > 0 {
				s += " OR "
			}
			s += "(" + part + ")"
		}
		where = append(where, s+")")
		args = append(args, scopeArgs...)
	}
	if q.Session != "" {
		where = append(where, "(session = ? OR id IN (SELECT id FROM session_jobs WHERE session IN (?, ?)))")
		args = append(args, q.Session, q.Session, "#"+sha256Hex(q.Session))
	}
	if q.Agent != "" {
		where = append(where, "agent = ?")
		args = append(args, q.Agent)
	}
	if q.Running {
		where = append(where, "status = 'running'")
	}
	if q.Active {
		where = append(where, "(status = 'running' OR pending <> 0 OR (turn = 'suspended' AND next_id IS NULL) OR status NOT IN ("+terminalSQL+"))")
	}
	if q.Since != nil {
		where = append(where, "(status NOT IN ("+terminalSQL+") OR pending <> 0 OR COALESCE(finished_ns, last_event_ns, created_ns) IS NULL OR COALESCE(finished_ns, last_event_ns, created_ns) >= ?)")
		args = append(args, q.Since.UTC().UnixNano())
	}
	query := "SELECT " + rowColumns + " FROM jobs"
	if len(where) > 0 {
		query += " WHERE "
		for i, w := range where {
			if i > 0 {
				query += " AND "
			}
			query += w
		}
	}
	var out []CatalogRow
	err := c.Read(func(tx *sql.Tx) error {
		rows, err := tx.Query(query, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			r, err := scanRow(rows)
			if err != nil {
				return err
			}
			out = append(out, r)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	if q.RetainedOnly {
		out = retained(out, time.Now())
	}
	return out, nil
}

// retained applies the legacy compact retention: entries indexed within 30
// days, at most the 10,000 newest.
func retained(rows []CatalogRow, now time.Time) []CatalogRow {
	cut := now.Add(-resultRetention)
	kept := rows[:0]
	for _, r := range rows {
		if r.Status == StatusRunning || r.Pending || !r.IndexedAt.Before(cut) {
			kept = append(kept, r)
		}
	}
	if len(kept) > maxIndexedJobs {
		sort.Slice(kept, func(i, j int) bool {
			if kept[i].IndexedAt.Equal(kept[j].IndexedAt) {
				return kept[i].ID < kept[j].ID
			}
			return kept[i].IndexedAt.After(kept[j].IndexedAt)
		})
		kept = kept[:maxIndexedJobs]
	}
	return kept
}

var terminalSQL = func() string {
	s := ""
	for i, st := range []Status{StatusComplete, StatusFailed, StatusCancelled, StatusCapacity, StatusUsageLimited, StatusOutputLimit, StatusAuthRequired, StatusInterrupted} {
		if i > 0 {
			s += ","
		}
		s += "'" + string(st) + "'"
	}
	return s
}()

// cleanAbs is filepath.Abs with an absolute input kept as is.
func cleanAbs(p string) (string, error) {
	if filepath.IsAbs(p) {
		return filepath.Clean(p), nil
	}
	return filepath.Abs(p)
}

// CatalogMembership is each indexed ID in a scope with whether it is active:
// an active live query opens only active and unknown names.
func CatalogMembership(sel Selection, checkouts []string, repo string) (map[string]bool, error) {
	c, err := catalogReader(sel)
	if err != nil {
		return nil, err
	}
	q := CatalogQuery{Checkouts: checkouts, Repo: repo}
	where, args := q.scopeWhere()
	out := map[string]bool{}
	err = c.Read(func(tx *sql.Tx) error {
		query := `SELECT id, COALESCE(status = 'running' OR pending <> 0 OR (turn = 'suspended' AND next_id IS NULL) OR status NOT IN (` + terminalSQL + `), 0) FROM jobs`
		if where != "" {
			query += " WHERE " + where
		}
		rows, err := tx.Query(query, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			var active bool
			if err := rows.Scan(&id, &active); err != nil {
				return err
			}
			out[id] = active
		}
		return rows.Err()
	})
	return out, err
}

// scopeWhere is the checkout and repository part of a query.
func (q CatalogQuery) scopeWhere() (string, []any) {
	var parts []string
	var args []any
	if len(q.Checkouts) > 0 {
		marks := strings.TrimSuffix(strings.Repeat("?,", len(q.Checkouts)), ",")
		parts = append(parts, "checkout IN ("+marks+") OR cwd IN ("+marks+")")
		for _, v := range q.Checkouts {
			args = append(args, v)
		}
		for _, v := range q.Checkouts {
			args = append(args, v)
		}
	}
	if q.Repo != "" {
		parts = append(parts, "repo = ?")
		args = append(args, q.Repo)
	}
	if len(parts) == 0 {
		return "", nil
	}
	return "((" + strings.Join(parts, ") OR (") + "))", args
}
