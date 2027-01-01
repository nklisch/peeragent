package app

import (
	"bufio"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/nklisch/peeragent/internal/jobs"
	"github.com/nklisch/peeragent/internal/version"
)

// Enumerate store membership every time. Only reuse a finished row whose facts
// live in this directory. Workers, open waits and claims can change elsewhere.
type settledRow struct {
	Stamp jobStamp
	Row   QueryRow
}

type jobStamp struct {
	Directory, Record, Size int64
	Revision                string
}

func stampJob(dir string) (jobStamp, bool) {
	// Writers replace files atomically and hold an owner while updating related
	// facts. Check job.json as well for older writers without a revision.
	info, err := os.Stat(dir)
	if err != nil {
		return jobStamp{}, false
	}
	record, err := os.Stat(filepath.Join(dir, "job.json"))
	if err != nil {
		return jobStamp{}, false
	}
	rev, err := jobs.ReadJobRevision(dir)
	if err != nil || rev.Owner != "" {
		return jobStamp{}, false
	}
	return jobStamp{info.ModTime().UnixNano(), record.ModTime().UnixNano(), record.Size(), rev.Revision}, true
}

type snapshotCache struct {
	path string
	rows map[string]*settledRow
}

func loadSnapshot(repo string) snapshotCache {
	root, err := jobs.StateRoot()
	if err != nil {
		return snapshotCache{}
	}
	cache, err := os.UserCacheDir()
	if err != nil {
		return snapshotCache{}
	}
	if testing.Testing() {
		cache = filepath.Dir(root)
	}
	key := sha256.Sum256([]byte(root + "\x00" + repo))
	path := filepath.Join(cache, "peeragent-snapshots", fmt.Sprintf("%x.json", key))
	// Stream the cached rows. On a large repository a second encoded copy
	// costs tens of megabytes alongside the rows returned by the query.
	rows := make(map[string]*settledRow)
	if f, err := os.Open(path); err == nil {
		defer f.Close()
		dec := json.NewDecoder(bufio.NewReader(f))
		for {
			var entry settledRow
			if dec.Decode(&entry) != nil || entry.Row.RecordDir == nil {
				break
			}
			rows[*entry.Row.RecordDir] = &entry
		}
	}
	return snapshotCache{path, rows}
}

// Competing readers may replace one another's copies. All hits still check
// the record, so a lost update only costs a fresh observation.
func (c snapshotCache) save(rows map[string]*settledRow) {
	dir := filepath.Dir(c.path)
	if os.MkdirAll(dir, 0700) != nil {
		return
	}
	f, err := os.CreateTemp(dir, ".snapshot-*")
	if err != nil {
		return
	}
	defer os.Remove(f.Name())
	b := bufio.NewWriter(f)
	enc := json.NewEncoder(b)
	for _, entry := range rows {
		if err = enc.Encode(entry); err != nil {
			break
		}
	}
	if err == nil {
		err = b.Flush()
	}
	if closeErr := f.Close(); err == nil && closeErr == nil {
		_ = os.Rename(f.Name(), c.path)
	}
}

func (r *queryRun) snapshot(c snapshotCache, dir string) (QueryRow, bool, jobStamp) {
	stamp, ok := stampJob(dir)
	if old, found := c.rows[dir]; ok && found && old.Stamp == stamp && old.Row.Version == version.Version &&
		old.Row.RecordDir != nil && *old.Row.RecordDir == dir && old.Row.JobID == filepath.Base(dir) {
		r.count("reused", 1)
		return old.Row, true, stamp
	}
	row, found := r.observe(dir)
	if ok && found && !rowActive(row) && row.ReadError == "" && !row.inferredResume {
		if after, stable := stampJob(dir); stable && after == stamp {
			return row, true, stamp
		}
	}
	return row, found, jobStamp{}
}
