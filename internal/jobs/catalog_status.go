package jobs

import (
	"database/sql"
	"os"
	"time"
)

// CatalogStatus is `peeragent catalog status`: read-only.
type CatalogStatus struct {
	Root         string    `json:"root"`
	Protocol     Protocol  `json:"protocol"`
	Marker       string    `json:"protocol_marker"`
	Generation   int64     `json:"generation,omitempty"`
	Catalog      string    `json:"catalog,omitempty"`
	SelectedAt   time.Time `json:"selected_at,omitempty"`
	Minor        int       `json:"minor,omitempty"`
	Rows         int       `json:"rows,omitempty"`
	Running      int       `json:"running,omitempty"`
	Pending      int       `json:"pending,omitempty"`
	Parked       int       `json:"parked,omitempty"`
	Removals     int       `json:"pending_removals,omitempty"`
	BacklogDirs  int       `json:"backlog_folders,omitempty"`
	BacklogArch  int       `json:"backlog_archives,omitempty"`
	BacklogMeta  int       `json:"backlog_metadata,omitempty"`
	WALBytes     int64     `json:"wal_bytes,omitempty"`
	DBBytes      int64     `json:"database_bytes,omitempty"`
	Conflicts    []string  `json:"protocol_conflicts,omitempty"`
	OlderWriters []string  `json:"older_writers,omitempty"`
	Problems     []string  `json:"problems,omitempty"`
}

func StatusOfCatalog() (CatalogStatus, error) {
	root, err := stateRoot()
	if err != nil {
		return CatalogStatus{}, err
	}
	st := CatalogStatus{Root: root, Marker: ProtocolMarker}
	sel, err := ReadSelection(root)
	if err != nil {
		st.Problems = append(st.Problems, err.Error())
		return st, nil
	}
	st.Protocol, st.Generation, st.SelectedAt = sel.Protocol, sel.Generation, sel.SelectedAt
	if older, err := olderWriters(root, ""); err != nil {
		st.Problems = append(st.Problems, err.Error())
	} else {
		st.OlderWriters = older
	}
	if !sel.Catalogued() {
		return st, nil
	}
	st.Catalog = sel.CatalogPath()
	st.Conflicts = ProtocolConflicts(sel)
	if info, err := os.Stat(st.Catalog); err == nil {
		st.DBBytes = info.Size()
	} else {
		st.Problems = append(st.Problems, ErrCatalogMissing.Error())
		return st, nil
	}
	if info, err := os.Stat(st.Catalog + "-wal"); err == nil {
		st.WALBytes = info.Size()
	}
	c, err := OpenCatalogReadOnly(st.Catalog)
	if err != nil {
		st.Problems = append(st.Problems, err.Error())
		return st, nil
	}
	defer c.Close()
	st.Minor = c.Minor
	age, _ := folderRetention()
	now := time.Now().UTC()
	err = c.Read(func(tx *sql.Tx) error {
		for _, q := range []struct {
			dst  *int
			sql  string
			args []any
		}{
			{&st.Rows, `SELECT COUNT(*) FROM jobs`, nil},
			{&st.Running, `SELECT COUNT(*) FROM jobs WHERE status = 'running'`, nil},
			{&st.Pending, `SELECT COUNT(*) FROM jobs WHERE pending <> 0`, nil},
			{&st.Parked, `SELECT COUNT(*) FROM parked`, nil},
			{&st.Removals, `SELECT COUNT(*) FROM removals`, nil},
			{&st.BacklogDirs, `SELECT COUNT(*) FROM jobs WHERE record_updated_ns < ? AND record_dir IS NOT NULL`, []any{now.Add(-age).UnixNano()}},
			{&st.BacklogArch, `SELECT COUNT(*) FROM archive WHERE archived_ns < ?`, []any{now.Add(-resultRetention).UnixNano()}},
			{&st.BacklogMeta, `SELECT COUNT(*) FROM jobs WHERE expires_ns < ? AND record_dir IS NULL`, []any{now.UnixNano()}},
		} {
			if err := tx.QueryRow(q.sql, q.args...).Scan(q.dst); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		st.Problems = append(st.Problems, err.Error())
	}
	return st, nil
}
