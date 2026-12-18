package jobs

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"

	sqlite "modernc.org/sqlite"
)

// The job catalog is one SQLite database in WAL mode at
// <state>/index/jobs.sqlite. Query keys are columns; the remaining listing
// fields are one JSON payload so a minor version adds them without a schema
// change. PRAGMA user_version holds major<<16 | minor: the selection pins the
// major, a same-major binary accepts any minor, and a minor upgrade only adds
// optional columns, indexes or payload members with safe defaults.
const (
	catalogMajor = 1
	catalogMinor = 0
)

func catalogVersion(major, minor int) int  { return major<<16 | minor }
func splitCatalogVersion(v int) (int, int) { return v >> 16, v & 0xffff }

const catalogSchema = `
CREATE TABLE jobs (
  id TEXT PRIMARY KEY,
  cwd TEXT NOT NULL,
  checkout TEXT,
  repo TEXT,
  record_dir TEXT,
  source TEXT NOT NULL,
  agent TEXT,
  session TEXT,
  account TEXT,
  session_account TEXT,
  created_ns INTEGER,
  last_event_ns INTEGER,
  finished_ns INTEGER,
  indexed_ns INTEGER NOT NULL,
  observed_ns INTEGER,
  status TEXT NOT NULL,
  turn TEXT,
  next_id TEXT,
  claim TEXT,
  attempt TEXT,
  launcher TEXT,
  worker TEXT,
  revision TEXT,
  pending INTEGER NOT NULL DEFAULT 0,
  expires_ns INTEGER,
  record_updated_ns INTEGER,
  payload TEXT NOT NULL DEFAULT '{}'
);
CREATE INDEX jobs_checkout ON jobs(checkout, created_ns DESC);
CREATE INDEX jobs_repo ON jobs(repo, created_ns DESC);
CREATE INDEX jobs_end ON jobs(COALESCE(finished_ns, last_event_ns, created_ns));
CREATE INDEX jobs_session ON jobs(agent, session, created_ns);
CREATE INDEX jobs_expiry ON jobs(expires_ns) WHERE expires_ns IS NOT NULL;
CREATE INDEX jobs_indexed ON jobs(indexed_ns DESC, id);
CREATE INDEX jobs_record_due ON jobs(record_updated_ns) WHERE record_updated_ns IS NOT NULL;
CREATE INDEX jobs_running ON jobs(account, id) WHERE status = 'running';
CREATE INDEX jobs_open ON jobs(id) WHERE status = 'running' OR pending <> 0 OR turn = 'suspended';
CREATE TABLE session_alias (
  key TEXT PRIMARY KEY,
  agent TEXT,
  session TEXT,
  cwd TEXT NOT NULL,
  job_id TEXT,
  at_ns INTEGER
);
CREATE TABLE session_jobs (
  session TEXT NOT NULL,
  id TEXT NOT NULL,
  cwd TEXT NOT NULL,
  PRIMARY KEY (session, id)
);
CREATE TABLE session_complete (session TEXT PRIMARY KEY);
CREATE TABLE checkouts (
  path TEXT PRIMARY KEY,
  repo TEXT NOT NULL
);
CREATE INDEX checkouts_repo ON checkouts(repo);
CREATE TABLE parked (id TEXT PRIMARY KEY, cwd TEXT NOT NULL);
CREATE TABLE archive (id TEXT PRIMARY KEY, archived_ns INTEGER NOT NULL);
CREATE INDEX archive_due ON archive(archived_ns);
CREATE TABLE removals (
  kind TEXT NOT NULL,
  key TEXT NOT NULL,
  path TEXT NOT NULL,
  at_ns INTEGER NOT NULL,
  PRIMARY KEY (kind, key)
);
CREATE TABLE meta (key TEXT PRIMARY KEY, value TEXT NOT NULL);
`

// minorMigrations[i] upgrades minor i to i+1 inside one short transaction.
// Each adds only optional columns with defaults, indexes or payload members.
var minorMigrations = []string{}

// Catalog is an open job catalog.
type Catalog struct {
	Path     string
	db       *sql.DB
	conn     *sql.Conn
	ReadOnly bool
	Full     bool
	Minor    int
}

// ErrCatalogMissing is a selected catalog whose database is gone: it needs
// `peeragent catalog repair`, never an empty rebuild on first use.
var ErrCatalogMissing = errors.New("the selected job catalog is missing; run peeragent catalog status")

func catalogDSN(path string, readOnly, full bool) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	slashed := filepath.ToSlash(abs)
	if !strings.HasPrefix(slashed, "/") {
		slashed = "/" + slashed
	}
	q := url.Values{}
	q.Add("_pragma", "busy_timeout(5000)")
	if readOnly {
		q.Set("mode", "ro")
		q.Add("_pragma", "query_only(1)")
	} else {
		q.Set("mode", "rw")
		q.Set("_txlock", "immediate")
		if full {
			q.Add("_pragma", "synchronous(FULL)")
		} else {
			q.Add("_pragma", "synchronous(NORMAL)")
		}
	}
	return (&url.URL{Scheme: "file", Path: slashed, RawQuery: q.Encode()}).String(), nil
}

// OpenCatalogReadOnly opens an existing catalog for a listing: no schema
// creation, write probe, immutable open or import.
func OpenCatalogReadOnly(path string) (*Catalog, error) {
	if _, err := os.Stat(path); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, ErrCatalogMissing
		}
		return nil, err
	}
	return openCatalog(path, true, false)
}

// OpenCatalog opens an existing catalog for writing. full selects the
// dedicated FULL-synchronous connection for aliases, activation and sole
// copies; observations use NORMAL.
func OpenCatalog(path string, full bool) (*Catalog, error) {
	if _, err := os.Stat(path); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, ErrCatalogMissing
		}
		return nil, err
	}
	return openCatalog(path, false, full)
}

func openCatalog(path string, readOnly, full bool) (*Catalog, error) {
	dsn, err := catalogDSN(path, readOnly, full)
	if err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(0)
	conn, err := db.Conn(context.Background())
	if err != nil {
		db.Close()
		return nil, err
	}
	c := &Catalog{Path: path, db: db, conn: conn, ReadOnly: readOnly, Full: full}
	if err := c.verify(); err != nil {
		c.Close()
		return nil, err
	}
	if !readOnly {
		if err := c.persistWAL(); err != nil {
			c.Close()
			return nil, err
		}
		if err := c.upgradeMinor(); err != nil {
			c.Close()
			return nil, err
		}
	}
	return c, nil
}

// verify checks WAL mode and the version at every open.
func (c *Catalog) verify() error {
	ctx := context.Background()
	var mode string
	if err := c.conn.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&mode); err != nil {
		return fmt.Errorf("read job catalog journal mode: %w", err)
	}
	if !strings.EqualFold(mode, "wal") {
		return fmt.Errorf("job catalog %s is not in WAL mode (%s)", c.Path, mode)
	}
	var v int
	if err := c.conn.QueryRowContext(ctx, "PRAGMA user_version").Scan(&v); err != nil {
		return err
	}
	major, minor := splitCatalogVersion(v)
	if major != catalogMajor {
		return fmt.Errorf("job catalog %s is major %d; this peeragent reads major %d", c.Path, major, catalogMajor)
	}
	c.Minor = minor
	return nil
}

// persistWAL keeps the WAL and shared-memory files after the last writer
// closes, so a read-only open still works where the directory is not writable.
func (c *Catalog) persistWAL() error {
	return c.conn.Raw(func(dc any) error {
		fc, ok := dc.(sqlite.FileControl)
		if !ok {
			return errors.New("sqlite driver lacks file control")
		}
		_, err := fc.FileControlPersistWAL("main", 1)
		return err
	})
}

func (c *Catalog) upgradeMinor() error {
	if c.Minor >= len(minorMigrations) || c.Minor >= catalogMinor {
		return nil
	}
	return c.Write(func(tx *sql.Tx) error {
		var v int
		if err := tx.QueryRow("PRAGMA user_version").Scan(&v); err != nil {
			return err
		}
		_, minor := splitCatalogVersion(v)
		for ; minor < catalogMinor && minor < len(minorMigrations); minor++ {
			if _, err := tx.Exec(minorMigrations[minor]); err != nil {
				return fmt.Errorf("upgrade job catalog to minor %d: %w", minor+1, err)
			}
		}
		_, err := tx.Exec(fmt.Sprintf("PRAGMA user_version=%d", catalogVersion(catalogMajor, minor)))
		return err
	})
}

func (c *Catalog) Close() error {
	if c == nil {
		return nil
	}
	if c.conn != nil {
		c.conn.Close()
	}
	return c.db.Close()
}

// Write runs one short BEGIN IMMEDIATE transaction. The caller does no file,
// process or Git work inside it.
func (c *Catalog) Write(fn func(*sql.Tx) error) error {
	if c.ReadOnly {
		return errors.New("job catalog opened read-only")
	}
	tx, err := c.conn.BeginTx(context.Background(), nil)
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

// Read runs fn in one read transaction. Callers copy the fields they need and
// return before inspecting files, processes or Git, or writing output.
func (c *Catalog) Read(fn func(*sql.Tx) error) error {
	tx, err := c.conn.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	return fn(tx)
}

// WALFrames counts outstanding WAL frames after a passive checkpoint.
func (c *Catalog) WALFrames() (busy, logFrames, checkpointed int, err error) {
	err = c.conn.QueryRowContext(context.Background(), "PRAGMA wal_checkpoint(PASSIVE)").Scan(&busy, &logFrames, &checkpointed)
	return
}

// InitCatalog creates a new empty catalog at path: private files, WAL mode,
// the schema and the version in one transaction. It refuses an existing file.
func InitCatalog(path string) (*Catalog, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("create job catalog: %w", err)
	}
	f.Close()
	for _, side := range []string{"-wal", "-shm"} {
		// SQLite creates its side files with the database's mode; create them
		// private first so no umask widens them.
		if g, err := os.OpenFile(path+side, os.O_CREATE|os.O_RDWR, 0o600); err == nil {
			g.Close()
		}
	}
	dsn, err := catalogDSN(path, false, true)
	if err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	conn, err := db.Conn(context.Background())
	if err != nil {
		db.Close()
		return nil, err
	}
	var mode string
	if err := conn.QueryRowContext(context.Background(), "PRAGMA journal_mode=WAL").Scan(&mode); err != nil || !strings.EqualFold(mode, "wal") {
		conn.Close()
		db.Close()
		if err == nil {
			err = fmt.Errorf("journal mode %s", mode)
		}
		return nil, fmt.Errorf("job catalog needs WAL on this filesystem: %w", err)
	}
	c := &Catalog{Path: path, db: db, conn: conn, Full: true}
	if err := c.persistWAL(); err != nil {
		c.Close()
		return nil, err
	}
	err = c.Write(func(tx *sql.Tx) error {
		if _, err := tx.Exec(catalogSchema); err != nil {
			return err
		}
		_, err := tx.Exec(fmt.Sprintf("PRAGMA user_version=%d", catalogVersion(catalogMajor, catalogMinor)))
		return err
	})
	if err != nil {
		c.Close()
		return nil, err
	}
	c.Minor = catalogMinor
	return c, nil
}

// Process-wide writable handles per catalog path: one NORMAL and one FULL.
var (
	catalogHandlesMu sync.Mutex
	catalogHandles   = map[string]*Catalog{}
)

func catalogFor(sel Selection, full bool) (*Catalog, error) {
	if !sel.Catalogued() {
		return nil, errors.New("job store serves files")
	}
	key := fmt.Sprintf("%s\x00%d", sel.CatalogPath(), sel.Generation)
	if full {
		key += "\x00full"
	}
	catalogHandlesMu.Lock()
	defer catalogHandlesMu.Unlock()
	if c := catalogHandles[key]; c != nil {
		return c, nil
	}
	c, err := OpenCatalog(sel.CatalogPath(), full)
	if err != nil {
		return nil, err
	}
	catalogHandles[key] = c
	return c, nil
}

// closeCatalogHandles drops cached handles (tests and activation).
func closeCatalogHandles() {
	catalogHandlesMu.Lock()
	defer catalogHandlesMu.Unlock()
	for k, c := range catalogHandles {
		c.Close()
		delete(catalogHandles, k)
	}
}
