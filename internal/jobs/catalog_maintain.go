package jobs

import (
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

// Catalog maintenance replaces the legacy whole-history walks (pruneRecords,
// pruneArchivedResults, PruneJobIndex) with indexed due selection. The command
// path selects due IDs, releases SQLite, then removes at most a small budget
// outside the originating job, session and pool locks, rotating past busy or
// protected entries; `peeragent catalog prune` collects a backlog in bulk.

// LaunchMaintenanceBudget is the due source removals each launch and each
// finish process [agent's call]: a start produces roughly one folder, one
// archive and one compact row, so eight slots per completed job leave room
// for a backlog without charging the first caller thousands of deletes.
const LaunchMaintenanceBudget = 4

// MaintainReport says what one pass did and what it left.
type MaintainReport struct {
	Removed           int      `json:"removed"`
	Skipped           int      `json:"skipped"`
	BacklogFolders    int      `json:"backlog_folders"`
	BacklogArchives   int      `json:"backlog_archives"`
	BacklogMetadata   int      `json:"backlog_metadata"`
	CandidatesChecked int      `json:"candidates_checked"`
	PendingRepaired   int      `json:"pending_repaired"`
	CandidatesLost    []string `json:"candidates_lost,omitempty"`
	Errors            []string `json:"errors,omitempty"`
}

// CandidateReconciler settles a running candidate whose worker is positively
// gone: the application installs its writer (reconcileWorker with its
// terminal and archive checks). Returns whether the job was settled.
var CandidateReconciler func(row CatalogRow) (bool, error)

func folderRetention() (time.Duration, error) {
	age := resultRetention
	if raw := os.Getenv("PEERAGENT_JOB_RETENTION"); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil || d <= 0 {
			return 0, fmt.Errorf("PEERAGENT_JOB_RETENTION must be a positive duration, got %q", raw)
		}
		age = d
	}
	return age, nil
}

type dueSource struct {
	kind string // "folder", "archive", "metadata"
	id   string
	path string
}

// MaintainCatalog runs one bounded pass: up to budget removals, and with
// checkCandidate one running candidate's identity check, rotating by ID.
func MaintainCatalog(sel Selection, budget int, checkCandidate bool) (MaintainReport, error) {
	var rep MaintainReport
	if !sel.Catalogued() {
		return rep, nil
	}
	c, err := catalogFor(sel, false)
	if err != nil {
		return rep, err
	}
	folderAge, err := folderRetention()
	if err != nil {
		return rep, err
	}
	now := time.Now().UTC()
	folderCut := now.Add(-folderAge).UnixNano()
	archiveCut := now.Add(-resultRetention).UnixNano()
	limit := budget * 4
	if budget <= 0 {
		limit = 0
	}
	var due []dueSource
	var candidate, pending *CatalogRow
	// One write transaction selects due work and advances the candidate
	// cursor; every file and process check happens after it commits.
	err = c.Write(func(tx *sql.Tx) error {
		count := func(q string, args ...any) int {
			var n int
			_ = tx.QueryRow(q, args...).Scan(&n)
			return n
		}
		rep.BacklogFolders = count(`SELECT COUNT(*) FROM jobs WHERE record_updated_ns < ? AND record_dir IS NOT NULL`, folderCut)
		rep.BacklogArchives = count(`SELECT COUNT(*) FROM archive WHERE archived_ns < ?`, archiveCut)
		rep.BacklogMetadata = count(`SELECT COUNT(*) FROM jobs WHERE expires_ns < ? AND record_dir IS NULL`, now.UnixNano())
		if limit > 0 {
			add := func(kind, q string, args ...any) error {
				rows, err := tx.Query(q, args...)
				if err != nil {
					return err
				}
				defer rows.Close()
				for rows.Next() {
					var d dueSource
					var path sql.NullString
					if err := rows.Scan(&d.id, &path); err != nil {
						return err
					}
					d.kind, d.path = kind, path.String
					due = append(due, d)
				}
				return rows.Err()
			}
			if err := add("folder", `SELECT id, record_dir FROM jobs WHERE record_updated_ns < ? AND record_dir IS NOT NULL ORDER BY record_updated_ns LIMIT ?`, folderCut, limit); err != nil {
				return err
			}
			if err := add("archive", `SELECT id, NULL FROM archive WHERE archived_ns < ? ORDER BY archived_ns LIMIT ?`, archiveCut, limit); err != nil {
				return err
			}
			if err := add("metadata", `SELECT id, cwd FROM jobs WHERE expires_ns < ? AND record_dir IS NULL AND pending = 0 AND status <> 'running' ORDER BY expires_ns LIMIT ?`, now.UnixNano(), limit); err != nil {
				return err
			}
			if err := add("metadata", `SELECT id, cwd FROM jobs WHERE record_dir IS NULL AND pending = 0 AND status <> 'running' AND id IN (SELECT id FROM jobs ORDER BY indexed_ns DESC, id LIMIT -1 OFFSET ?) LIMIT ?`, maxIndexedJobs, limit); err != nil {
				return err
			}
		}
		// One pending row a pass, rotating by ID, is repaired from its files.
		{
			var cursor string
			_ = tx.QueryRow(`SELECT value FROM meta WHERE key = 'pending_cursor'`).Scan(&cursor)
			r, err := scanRow(tx.QueryRow(`SELECT `+rowColumns+` FROM jobs WHERE pending <> 0 AND id > ? ORDER BY id LIMIT 1`, cursor))
			if errors.Is(err, sql.ErrNoRows) {
				r, err = scanRow(tx.QueryRow(`SELECT ` + rowColumns + ` FROM jobs WHERE pending <> 0 ORDER BY id LIMIT 1`))
			}
			if err == nil {
				pending = &r
				if _, err := tx.Exec(`INSERT OR REPLACE INTO meta(key, value) VALUES ('pending_cursor', ?)`, r.ID); err != nil {
					return err
				}
			} else if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		if checkCandidate {
			var cursor string
			_ = tx.QueryRow(`SELECT value FROM meta WHERE key = 'candidate_cursor'`).Scan(&cursor)
			r, err := scanRow(tx.QueryRow(`SELECT `+rowColumns+` FROM jobs WHERE status = 'running' AND id > ? ORDER BY id LIMIT 1`, cursor))
			if errors.Is(err, sql.ErrNoRows) {
				r, err = scanRow(tx.QueryRow(`SELECT ` + rowColumns + ` FROM jobs WHERE status = 'running' ORDER BY id LIMIT 1`))
			}
			if err == nil {
				candidate = &r
				if _, err := tx.Exec(`INSERT OR REPLACE INTO meta(key, value) VALUES ('candidate_cursor', ?)`, r.ID); err != nil {
					return err
				}
			} else if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return rep, err
	}
	for _, d := range due {
		if rep.Removed >= budget {
			break
		}
		removed, err := removeDue(sel, c, d, folderAge, now)
		if err != nil {
			rep.Errors = append(rep.Errors, fmt.Sprintf("%s %s: %v", d.kind, d.id, err))
		}
		if removed {
			rep.Removed++
		} else {
			rep.Skipped++
		}
	}
	if pending != nil && PendingRepairer != nil {
		if err := PendingRepairer(*pending); err != nil {
			rep.Errors = append(rep.Errors, fmt.Sprintf("pending %s: %v", pending.ID, err))
		} else {
			rep.PendingRepaired++
		}
	}
	if candidate != nil {
		rep.CandidatesChecked++
		if candidate.Worker != nil && candidate.Worker.Gone() && CandidateReconciler != nil {
			settled, err := CandidateReconciler(*candidate)
			if err != nil {
				rep.Errors = append(rep.Errors, fmt.Sprintf("candidate %s: %v", candidate.ID, err))
			}
			if settled {
				rep.CandidatesLost = append(rep.CandidatesLost, candidate.ID)
			}
		}
	}
	return rep, nil
}

// removeDue rechecks one due source under its owner's guard, with a
// nonblocking attempt, records the pending deletion, removes it and clears
// the record. A busy, protected or no-longer-due entry is skipped.
func removeDue(sel Selection, c *Catalog, d dueSource, folderAge time.Duration, now time.Time) (bool, error) {
	switch d.kind {
	case "folder":
		return removeDueFolder(c, d, folderAge, now)
	case "archive":
		return removeDueArchive(sel, c, d.id, now)
	case "metadata":
		return removeDueMetadata(c, d.id, d.path, now)
	}
	return false, nil
}

func markRemoval(c *Catalog, kind, key, path string, now time.Time) error {
	return c.Write(func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT OR REPLACE INTO removals(kind, key, path, at_ns) VALUES (?,?,?,?)`, kind, key, path, now.UnixNano())
		return err
	})
}

func removeDueFolder(c *Catalog, d dueSource, folderAge time.Duration, now time.Time) (bool, error) {
	dir := d.path
	if !ownedRecord(dir) || filepath.Base(dir) != d.id {
		return false, nil
	}
	// Never follow a symlink for deletion.
	for _, p := range []string{dir, filepath.Dir(dir), filepath.Dir(filepath.Dir(dir))} {
		info, err := os.Lstat(p)
		if errors.Is(err, fs.ErrNotExist) {
			return false, clearFolder(c, d.id)
		}
		if err != nil {
			return false, err
		}
		if !info.IsDir() {
			return false, fmt.Errorf("unexpected record path %s", p)
		}
	}
	var protected bool
	_ = c.Read(func(tx *sql.Tx) error {
		var one int
		protected = tx.QueryRow(`SELECT 1 FROM parked WHERE id = ?`, d.id).Scan(&one) == nil
		return nil
	})
	if protected {
		return false, nil
	}
	removed := false
	err := withFileLockWait(filepath.Join(dir, "lock"), 0, func() error {
		info, err := os.Stat(filepath.Join(dir, "job.json"))
		if err != nil {
			return err
		}
		cut := now.Add(-folderAge)
		if !info.ModTime().Before(cut) {
			return nil
		}
		job, err := loadJobFile(dir)
		if err != nil || job.ID != d.id || !IsTerminalStatus(job.Status) || !job.UpdatedAt.Before(cut) {
			return nil
		}
		if err := markRemoval(c, "folder", d.id, dir, now); err != nil {
			return err
		}
		if err := os.RemoveAll(dir); err != nil {
			return err
		}
		removed = true
		return nil
	})
	if errors.Is(err, ErrLockBusy) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if removed {
		return true, clearFolder(c, d.id)
	}
	return false, nil
}

func clearFolder(c *Catalog, id string) error {
	return c.Write(func(tx *sql.Tx) error {
		if _, err := tx.Exec(`UPDATE jobs SET record_dir = NULL, record_updated_ns = NULL WHERE id = ?`, id); err != nil {
			return err
		}
		_, err := tx.Exec(`DELETE FROM removals WHERE kind = 'folder' AND key = ?`, id)
		return err
	})
}

// resultLockPath is the external guard for a job's terminal winner and its
// sources: 256 persistent lock files, keyed by the first hash byte.
func resultLockPath(root, id string) string {
	return filepath.Join(root, "index", "result-locks", sha256Hex(id)[:2])
}

func removeDueArchive(sel Selection, c *Catalog, id string, now time.Time) (bool, error) {
	path := filepath.Join(sel.Root, "index", "results", sha256Hex(id))
	lock := resultLockPath(sel.Root, id)
	if err := os.MkdirAll(filepath.Dir(lock), 0o700); err != nil {
		return false, err
	}
	removed := false
	err := withFileLockWait(lock, 0, func() error {
		info, err := os.Lstat(path)
		if errors.Is(err, fs.ErrNotExist) {
			removed = true
			return nil
		}
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() || !info.ModTime().Before(now.Add(-resultRetention)) {
			return nil
		}
		if err := markRemoval(c, "archive", id, path, now); err != nil {
			return err
		}
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		removed = true
		return nil
	})
	if errors.Is(err, ErrLockBusy) {
		return false, nil
	}
	if err != nil || !removed {
		return false, err
	}
	return true, c.Write(func(tx *sql.Tx) error {
		if _, err := tx.Exec(`DELETE FROM archive WHERE id = ?`, id); err != nil {
			return err
		}
		_, err := tx.Exec(`DELETE FROM removals WHERE kind = 'archive' AND key = ?`, id)
		return err
	})
}

// removeDueMetadata drops an expired compact row. Expiry can never hide an
// existing record or release a live claim: a row whose folder still exists,
// or that a parked turn or running state protects, stays.
func removeDueMetadata(c *Catalog, id, cwd string, now time.Time) (bool, error) {
	if cwd != "" {
		if dir := recordDirFor(id, cwd); dir != "" {
			if _, err := os.Stat(filepath.Join(dir, "job.json")); err == nil {
				return false, c.Write(func(tx *sql.Tx) error {
					_, err := tx.Exec(`UPDATE jobs SET record_dir = ? WHERE id = ? AND record_dir IS NULL`, dir, id)
					return err
				})
			}
		}
	}
	var gone bool
	err := c.Write(func(tx *sql.Tx) error {
		res, err := tx.Exec(`DELETE FROM jobs WHERE id = ? AND record_dir IS NULL AND pending = 0 AND status <> 'running'
 AND id NOT IN (SELECT id FROM parked)
 AND (expires_ns < ? OR id IN (SELECT id FROM jobs ORDER BY indexed_ns DESC, id LIMIT -1 OFFSET ?))`, id, now.UnixNano(), maxIndexedJobs)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		gone = n > 0
		return nil
	})
	return gone, err
}

// RecoverRemovals finishes deletions a crash interrupted: a recorded pending
// removal whose source is gone clears its row; one still present is retried
// by the next pass.
func RecoverRemovals(sel Selection) (int, error) {
	c, err := catalogFor(sel, false)
	if err != nil {
		return 0, err
	}
	type pending struct{ kind, key, path string }
	var list []pending
	if err := c.Read(func(tx *sql.Tx) error {
		rows, err := tx.Query(`SELECT kind, key, path FROM removals`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var p pending
			if err := rows.Scan(&p.kind, &p.key, &p.path); err != nil {
				return err
			}
			list = append(list, p)
		}
		return rows.Err()
	}); err != nil {
		return 0, err
	}
	n := 0
	for _, p := range list {
		if _, err := os.Lstat(p.path); err == nil {
			continue
		}
		var err error
		switch p.kind {
		case "folder":
			err = clearFolder(c, p.key)
		case "archive":
			err = c.Write(func(tx *sql.Tx) error {
				if _, err := tx.Exec(`DELETE FROM archive WHERE id = ?`, p.key); err != nil {
					return err
				}
				_, err := tx.Exec(`DELETE FROM removals WHERE kind = 'archive' AND key = ?`, p.key)
				return err
			})
		}
		if err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}
