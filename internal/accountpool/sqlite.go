package accountpool

import (
	"bufio"
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

const database = "pool.sqlite"

// Readings are kept whole for fullHistory, then the last of each hour until
// allHistory. The page shows an account's newest 24. Every write reads and syncs
// parts of this file under the pool's lock, so it has to stay small.
const (
	fullHistory = 2 * time.Hour
	allHistory  = 14 * 24 * time.Hour
)

// Callers hold pool.lock except for a read-only plan. Keep transactions short
// and use the default rollback journal so copying a closed database suffices.
func (s Store) openDB(readOnly bool) (*sql.DB, error) {
	path := s.Path(database)
	if readOnly {
		if _, err := os.Stat(path); err != nil {
			return nil, err
		}
	} else {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
		if err != nil {
			return nil, err
		}
		if err = f.Close(); err != nil {
			return nil, err
		}
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	slashed := filepath.ToSlash(abs)
	if !strings.HasPrefix(slashed, "/") {
		slashed = "/" + slashed
	}
	uri := url.URL{Scheme: "file", Path: slashed, RawQuery: "mode=rw"}
	if readOnly {
		uri.RawQuery = "mode=ro"
	}
	db, err := sql.Open("sqlite", uri.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err = db.Exec("PRAGMA busy_timeout=30000"); err == nil && !readOnly {
		err = s.migrate(db)
	}
	if err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

// Version and imported rows commit together. Leave the old logs intact as
// recovery copies, including every sample later retired by compaction.
func (s Store) migrate(db *sql.DB) error {
	var version int
	if err := db.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	if version == 1 {
		return nil
	}
	if version != 0 {
		return fmt.Errorf("unsupported pool database version %d", version)
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.Exec(`
 CREATE TABLE current (id INTEGER PRIMARY KEY, data BLOB NOT NULL, compacted INTEGER DEFAULT 0);
 CREATE TABLE history (id INTEGER PRIMARY KEY, account TEXT, family TEXT, stamp INTEGER, data BLOB NOT NULL);
 CREATE INDEX samples ON history(account,family,stamp DESC,id DESC);
 CREATE INDEX by_time ON history(stamp);
 CREATE TABLE events (id INTEGER PRIMARY KEY, data BLOB NOT NULL);
 PRAGMA user_version=1;`); err != nil {
		return err
	}
	var st State
	if err = readJSON(s.Path("state.json"), &st); err != nil {
		return err
	}
	var q quotaFile
	if err = readJSON(s.Path("quota.json"), &q); err != nil {
		return err
	}
	data, err := json.Marshal(quotaOf(q.overlay(st)))
	if err != nil {
		return err
	}
	if _, err = tx.Exec("INSERT INTO current(id,data) VALUES(1,?)", data); err != nil {
		return err
	}
	if err = importLog(s.Path("quota-history.jsonl"), func(e QuotaHistoryEntry) error { return insertReading(tx, e) }); err != nil {
		return err
	}
	if err = importLog(s.Path("events.jsonl"), func(e Event) error { return insertEvent(tx, e) }); err != nil {
		return err
	}
	return tx.Commit()
}

func importLog[T any](path string, insert func(T) error) error {
	f, err := os.Open(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	r := bufio.NewReader(f)
	for line := 1; ; line++ {
		data, err := r.ReadBytes('\n')
		if len(bytes.TrimSpace(data)) > 0 {
			var v T
			if json.Unmarshal(data, &v) != nil {
				return fmt.Errorf("invalid pool record in %s at line %d", path, line)
			}
			if e := insert(v); e != nil {
				return e
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

func insertReading(tx *sql.Tx, e QuotaHistoryEntry) error {
	data, err := json.Marshal(e)
	if err != nil {
		return err
	}
	_, err = tx.Exec("INSERT INTO history(account,family,stamp,data) VALUES(?,?,?,?)", e.Account, e.Group, e.At.UnixNano(), data)
	return err
}

func insertEvent(tx *sql.Tx, e Event) error {
	data, err := json.Marshal(e)
	if err != nil {
		return err
	}
	_, err = tx.Exec("INSERT INTO events(data) VALUES(?)", data)
	return err
}

// Compact only complete UTC hours. A later reading wins ties by insertion
// order. Run on writes so opening a migrated pool first preserves every row.
func save(db *sql.DB, now time.Time, quota []byte, history []QuotaHistoryEntry, events []Event) error {
	if quota == nil && len(history) == 0 && len(events) == 0 {
		return nil
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if quota != nil {
		if _, err = tx.Exec("UPDATE current SET data=? WHERE id=1", quota); err != nil {
			return err
		}
	}
	for _, e := range history {
		if err = insertReading(tx, e); err != nil {
			return err
		}
	}
	if len(history) > 0 {
		var start int64
		if err = tx.QueryRow("SELECT compacted FROM current WHERE id=1").Scan(&start); err != nil {
			return err
		}
		// Revisit a previous hour only for a backdated sample.
		for _, e := range history {
			start = min(start, e.At.Truncate(time.Hour).UnixNano())
		}
		end := now.Add(-fullHistory).Truncate(time.Hour).UnixNano()
		if start < end {
			// One hour that holds readings a write: a backlog read through a
			// cold database at once would hold the pool's lock for minutes.
			var first sql.NullInt64
			if err = tx.QueryRow("SELECT min(stamp) FROM history WHERE stamp>=?", start).Scan(&first); err != nil {
				return err
			}
			if first.Valid {
				start = max(start, time.Unix(0, first.Int64).Truncate(time.Hour).UnixNano())
				end = min(end, start+int64(time.Hour))
			}
		}
		if start < end {
			_, err = tx.Exec(`DELETE FROM history WHERE id IN (
    SELECT id FROM (SELECT id,row_number() OVER (
     PARTITION BY account,family,stamp/3600000000000 ORDER BY stamp DESC,id DESC
    ) AS n FROM history WHERE stamp>=? AND stamp<?) WHERE n>1)`, start, end)
			if err != nil {
				return err
			}
			if _, err = tx.Exec("DELETE FROM history WHERE stamp<?", now.Add(-allHistory).UnixNano()); err != nil {
				return err
			}
			if _, err = tx.Exec("UPDATE current SET compacted=? WHERE id=1", end); err != nil {
				return err
			}
		}
	}
	for _, e := range events {
		if err = insertEvent(tx, e); err != nil {
			return err
		}
	}
	if len(events) > 0 {
		if _, err = tx.Exec("DELETE FROM events WHERE id <= (SELECT id FROM events ORDER BY id DESC LIMIT 1 OFFSET ?)", eventsKept); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func records[T any](db *sql.DB, query string, args ...any) ([]T, error) {
	rows, err := db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []T
	for rows.Next() {
		var data []byte
		if err = rows.Scan(&data); err != nil {
			return nil, err
		}
		var v T
		if err = json.Unmarshal(data, &v); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func (s Store) readRecords(fn func(*sql.DB) error) error {
	if _, err := os.Stat(s.Root); os.IsNotExist(err) {
		return nil
	}
	return s.Wait.Lock(s.Path("pool.lock"), func() error {
		db, err := s.openDB(false)
		if err != nil {
			return err
		}
		defer db.Close()
		return fn(db)
	})
}

// Events returns recent events oldest first.
func (s Store) Events() (out []Event, err error) {
	out, err = s.RecentEvents(eventsKept)
	slices.Reverse(out)
	return
}

// RecentEvents returns the latest n events, newest first for the page.
func (s Store) RecentEvents(n int) (out []Event, err error) {
	err = s.readRecords(func(db *sql.DB) error {
		out, err = records[Event](db, "SELECT data FROM events ORDER BY id DESC LIMIT ?", n)
		return err
	})
	return
}

func (s Store) QuotaHistory() (out []QuotaHistoryEntry, err error) {
	err = s.readRecords(func(db *sql.DB) error {
		out, err = records[QuotaHistoryEntry](db, "SELECT data FROM history ORDER BY stamp,id")
		return err
	})
	return
}

// RecentHistory reads only the last 24 points per group for one open row.
func (s Store) RecentHistory(name string) (out []QuotaHistoryEntry, err error) {
	err = s.readRecords(func(db *sql.DB) error {
		out, err = records[QuotaHistoryEntry](db, `SELECT data FROM history WHERE id IN (
    SELECT id FROM (SELECT id,row_number() OVER (PARTITION BY family ORDER BY stamp DESC,id DESC) n
    FROM history WHERE account=?) WHERE n<=24) ORDER BY stamp DESC,id DESC`, name)
		return err
	})
	return
}
