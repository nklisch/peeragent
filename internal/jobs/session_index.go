package jobs

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// The session index answers "which jobs belong to this session" from one small
// folder a session, so a resume, its inbox carryover and `list --session` read
// only that session's jobs, wherever each ran, instead of walking every job the
// user ever started. A folder marked complete holds every job of its session;
// an older session is completed once from the full index the first time it is
// asked for.
const sessionIndexComplete = "complete"

func sessionIndexDir(session string) (string, error) {
	path, err := indexPath("session-jobs", session)
	if err != nil {
		return "", err
	}
	return path, nil
}

// IndexSessionJob records that job id of session runs in cwd.
func IndexSessionJob(session, id, cwd string) error {
	if strings.TrimSpace(session) == "" {
		return nil
	}
	if err := ValidateID(id); err != nil {
		return err
	}
	dir, err := sessionIndexDir(session)
	if err != nil {
		return err
	}
	cwd, err = filepath.Abs(cwd)
	if err != nil {
		return err
	}
	return publish(func() error { return writeIndexFile(filepath.Join(dir, id), []byte(cwd)) },
		func(sel Selection) error { return catalogPublishSessionJob(sel, session, id, cwd) })
}

// MarkSessionIndexed says session's folder now holds every one of its jobs: a
// session that began in a job indexed here, or one completed from the full index.
func MarkSessionIndexed(session string) error {
	if strings.TrimSpace(session) == "" {
		return nil
	}
	dir, err := sessionIndexDir(session)
	if err != nil {
		return err
	}
	return publish(func() error { return writeIndexFile(filepath.Join(dir, sessionIndexComplete), []byte("1")) },
		func(sel Selection) error { return catalogMarkSessionComplete(sel, session) })
}

// SessionIndex lists the jobs recorded for session, oldest id first, and
// whether the list is complete.
func SessionIndex(session string) ([]JobRef, bool, error) {
	if sel, err := readSelection(); err != nil {
		return nil, false, err
	} else if sel.Catalogued() {
		return catalogSessionIndex(sel, session)
	}
	dir, err := sessionIndexDir(session)
	if err != nil {
		return nil, false, err
	}
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("read session index: %w", err)
	}
	complete := false
	var refs []JobRef
	for _, entry := range entries {
		name := entry.Name()
		if name == sessionIndexComplete {
			complete = true
			continue
		}
		if !entry.Type().IsRegular() || ValidateID(name) != nil {
			continue
		}
		data, err := ReadFile(filepath.Join(dir, name))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, false, err
		}
		if cwd := strings.TrimSpace(string(data)); filepath.IsAbs(cwd) {
			refs = append(refs, JobRef{ID: name, CWD: cwd})
		}
	}
	sort.Slice(refs, func(i, j int) bool { return refs[i].ID < refs[j].ID })
	return refs, complete, nil
}

// KeyedLaunch is the job a caller key already named.
type KeyedLaunch struct {
	Key string `json:"key"`
	ID  string `json:"id"`
	CWD string `json:"cwd"`
}

func keyPath(key string) (string, error) {
	return indexPath("keys", key)
}

// ValidateKey refuses an empty or multi-line caller key.
func ValidateKey(key string) error {
	if strings.TrimSpace(key) == "" || strings.ContainsAny(key, "\r\n") || len(key) > 512 {
		return fmt.Errorf("--key takes one line of at most 512 bytes; got %q", key)
	}
	return nil
}

// WithLaunchKey runs launch under key's lock: when the key already names a job
// whose record still exists, found returns it and launch never runs; otherwise
// launch starts the job and its id is recorded under the key. A key whose job
// record is gone launches again.
func WithLaunchKey(key string, found func(KeyedLaunch) (bool, error), launch func() (KeyedLaunch, error)) (KeyedLaunch, bool, error) {
	path, err := keyPath(key)
	if err != nil {
		return KeyedLaunch{}, false, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return KeyedLaunch{}, false, err
	}
	var out KeyedLaunch
	reused := false
	err = withFileLock(path+".lock", func() error {
		data, err := ReadFile(path)
		if err == nil {
			var prior KeyedLaunch
			if json.Unmarshal(data, &prior) == nil && prior.Key == key && ValidateID(prior.ID) == nil {
				ok, err := found(prior)
				if err != nil {
					return err
				}
				if ok {
					out, reused = prior, true
					return nil
				}
			}
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		launched, err := launch()
		if err != nil {
			return err
		}
		launched.Key = key
		encoded, err := json.Marshal(launched)
		if err != nil {
			return err
		}
		out = launched
		return writeIndexFile(path, encoded)
	})
	return out, reused, err
}

// OpenContinuations are the suspended turns not yet claimed by a resume, from
// a small folder of their ids: what `list --parked` and heavy's unwatched
// check read without walking every job.
func OpenContinuations() ([]JobRef, error) {
	if sel, err := readSelection(); err != nil {
		return nil, err
	} else if sel.Catalogued() {
		return catalogParked(sel)
	}
	path, err := indexPath("parked", "")
	if err != nil {
		return nil, err
	}
	dir := filepath.Dir(path)
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var refs []JobRef
	for _, entry := range entries {
		if !entry.Type().IsRegular() || ValidateID(entry.Name()) != nil {
			continue
		}
		data, err := ReadFile(filepath.Join(dir, entry.Name()))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if cwd := strings.TrimSpace(string(data)); filepath.IsAbs(cwd) {
			refs = append(refs, JobRef{ID: entry.Name(), CWD: cwd})
		}
	}
	sort.Slice(refs, func(i, j int) bool { return refs[i].ID < refs[j].ID })
	return refs, nil
}

func continuationPath(id string) (string, error) {
	if err := ValidateID(id); err != nil {
		return "", err
	}
	path, err := indexPath("parked", "")
	if err != nil {
		return "", err
	}
	return filepath.Join(filepath.Dir(path), id), nil
}

// OpenContinuation lists a suspended turn until its resume is claimed.
func OpenContinuation(id, cwd string) error {
	path, err := continuationPath(id)
	if err != nil {
		return err
	}
	return publish(func() error { return writeIndexFile(path, []byte(cwd)) },
		func(sel Selection) error { return catalogSetParked(sel, id, cwd, true) })
}

// CloseContinuation removes a turn from the open list once its resume is claimed.
func CloseContinuation(id string) error {
	path, err := continuationPath(id)
	if err != nil {
		return err
	}
	return publish(func() error {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	}, func(sel Selection) error { return catalogSetParked(sel, id, "", false) })
}
