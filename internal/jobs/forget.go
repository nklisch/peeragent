package jobs

import (
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// Forget removes one settled job: its record folder and every index entry
// naming it (compact metadata, running marker, parked entry, session
// membership and archived result), under the job's terminal lock and the
// protocol the root serves. It refuses a job that is not terminal, a parked
// turn and a symlinked folder: explicit cleanup never reaches a job a
// session may still own.
func (s Store) Forget(id string) error {
	dir, err := s.jobDir(id)
	if err != nil {
		return err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("job %s's record %s is not a folder", id, dir)
	}
	var session string
	err = s.WithTerminalLock(id, false, func() error {
		job, err := s.Load(id)
		if err != nil {
			return err
		}
		if job.ID != id || !IsTerminalStatus(job.Status) {
			return fmt.Errorf("job %s is %s: only a settled job is forgotten", id, job.Status)
		}
		if refs, _ := OpenContinuations(); refs != nil {
			for _, r := range refs {
				if r.ID == id {
					return fmt.Errorf("job %s is a parked turn", id)
				}
			}
		}
		session = job.Session()
		return os.RemoveAll(dir)
	})
	if err != nil {
		return err
	}
	return WithResultLock(id, false, func() error {
		return publish(func() error { return forgetFiles(id, session) },
			func(sel Selection) error { return forgetRows(sel, id) })
	})
}

func forgetFiles(id, session string) error {
	var errs []error
	remove := func(kind, key string) {
		path, err := indexPath(kind, key)
		if err == nil {
			err = os.Remove(path)
		}
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	remove("jobs", id)
	remove("running", id)
	remove("results", id)
	if path, err := continuationPath(id); err == nil {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	if session != "" {
		if dir, err := sessionIndexDir(session); err == nil {
			if err := os.Remove(filepath.Join(dir, id)); err != nil && !errors.Is(err, fs.ErrNotExist) {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

func forgetRows(sel Selection, id string) error {
	if path, err := indexPath("results", id); err == nil {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	c, err := catalogFor(sel, true)
	if err != nil {
		return err
	}
	return c.Write(func(tx *sql.Tx) error {
		for _, q := range []string{`DELETE FROM jobs WHERE id = ?`, `DELETE FROM archive WHERE id = ?`,
			`DELETE FROM session_jobs WHERE id = ?`, `DELETE FROM parked WHERE id = ?`} {
			if _, err := tx.Exec(q, id); err != nil {
				return err
			}
		}
		return nil
	})
}
