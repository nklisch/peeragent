package jobs

import (
	"database/sql"
	"path/filepath"
	"sync"
	"time"
)

// Mailbox, cursor and claim changes are published from the job's critical
// section that made them, after the files and before the job lock is
// released, on a catalog root. A restricted child writes its folder alone
// and publishes nothing; the parent resamples under the lock at its next
// publication and before sealing (Resample). A failed publication leaves
// the earlier dated observation and never repeats a delivery.

var (
	touchedMu sync.Mutex
	touched   = map[string]bool{}
)

// touch notes that a critical section changed job dir's mailbox or claim.
func touch(dir string) {
	touchedMu.Lock()
	touched[dir] = true
	touchedMu.Unlock()
}

func takeTouched(dir string) bool {
	touchedMu.Lock()
	defer touchedMu.Unlock()
	was := touched[dir]
	delete(touched, dir)
	return was
}

// Resample asks the current critical section to publish the job's mailbox
// and claim observations again, as its parent does before sealing.
func (s Store) Resample(id string) {
	if dir, err := s.jobDir(id); err == nil {
		touch(dir)
	}
}

// publishObservations runs at the end of a critical section that touched
// the job's mailbox or claim, holding the job lock and the mode guard.
func (s Store) publishObservations(id, dir string) {
	if s.local || !takeTouched(dir) {
		return
	}
	sel, held := HeldSelection()
	if !held || !sel.Catalogued() || sel.Unguarded {
		return
	}
	var stats *MessageStats
	if m, err := s.ObserveMailbox(id); err == nil {
		st := m.Stats()
		stats = &st
	}
	next, hasClaim := "", false
	if claim, err := s.ReadResumeClaim(id); err == nil {
		hasClaim = true
		if claim != nil && claim.Failed == "" {
			next = claim.Job
		}
	}
	_ = catalogPublishObservations(sel, id, stats, hasClaim, next)
}

func catalogPublishObservations(sel Selection, id string, stats *MessageStats, hasClaim bool, next string) error {
	c, err := catalogFor(sel, false)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	return c.Write(func(tx *sql.Tx) error {
		row, found, err := readRow(tx, id)
		if err != nil || !found {
			return err
		}
		if stats != nil {
			row.Payload.Messages, row.Payload.MessagesAt = stats, &now
		}
		if hasClaim && next != "" {
			row.NextID = next
		} else if hasClaim && row.NextID != "" {
			// A cleared claim whose job was never created returns the turn
			// to suspended; a successor that exists stays.
			var one int
			if tx.QueryRow(`SELECT 1 FROM jobs WHERE id = ?`, row.NextID).Scan(&one) != nil {
				row.NextID = ""
			}
		}
		row.ObservedAt = &now
		return putRow(tx, row)
	})
}

// markPending records, before a writer changes a settled record, that the
// row may lag its files: a crash between the file write and the commit
// leaves a pending candidate, never a silently stale settled row.
func markPending(sel Selection, id string) error {
	c, err := catalogFor(sel, false)
	if err != nil {
		return err
	}
	return c.Write(func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE jobs SET pending = 1, expires_ns = NULL WHERE id = ?`, id)
		return err
	})
}

// PendingRepairer republishes a pending row from its files under the job's
// writer lock; the application installs it (repairPending).
var PendingRepairer func(row CatalogRow) error

// pendingDir is the folder a job's files are in, for the touch set.
func pendingDir(s Store, id string) string {
	dir, err := s.jobDir(id)
	if err != nil {
		return filepath.Join(s.Root, id)
	}
	return dir
}

// MarkPendingForTest marks a row pending as a writer does before changing a
// settled record, for tests that stop a writer between file and commit.
func MarkPendingForTest(sel Selection, id string) error { return markPending(sel, id) }
