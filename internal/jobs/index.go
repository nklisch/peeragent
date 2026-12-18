package jobs

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"testing"
)

// Separate per-job files avoid lost updates between simultaneous launches.
// Job entries may be legacy directory strings or compact JSON metadata.

func sha256Hex(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

// A test binary never reaches the user's real state root by default: with
// PEERAGENT_STATE_DIR unset it gets a private temporary root for the whole
// process, exported so the workers it starts use it too. A test that wants
// a particular root sets PEERAGENT_STATE_DIR itself
// (TestTestsNeverReachTheRealStateRoot guards this).
var (
	testRootOnce sync.Once
	testRoot     string
	testRootErr  error
)

func isolatedTestRoot() (string, error) {
	testRootOnce.Do(func() {
		testRoot, testRootErr = os.MkdirTemp("", "peeragent-test-state-")
		if testRootErr == nil {
			testRootErr = os.Setenv("PEERAGENT_STATE_DIR", testRoot)
		}
	})
	return testRoot, testRootErr
}

func stateRoot() (string, error) {
	root := os.Getenv("PEERAGENT_STATE_DIR")
	if root == "" && testing.Testing() {
		return isolatedTestRoot()
	}
	if root == "" {
		base, err := os.UserCacheDir()
		if err != nil {
			return "", err
		}
		root = filepath.Join(base, "peeragent")
	}
	if filepath.IsAbs(root) {
		return filepath.Clean(root), nil
	}
	return filepath.Abs(root)
}

func indexPath(kind, key string) (string, error) {
	root, err := stateRoot()
	if err != nil {
		return "", err
	}
	return filepath.Join(root, "index", kind, sha256Hex(key)), nil
}

func writeIndex(kind, key, cwd string) error {
	path, err := indexPath(kind, key)
	if err != nil {
		return err
	}
	cwd, err = filepath.Abs(cwd)
	if err != nil {
		return err
	}
	return writeIndexFile(path, []byte(cwd))
}

func writeIndexFile(path string, content []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	file, err := os.CreateTemp(filepath.Dir(path), ".index-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	if _, err := file.Write(content); err != nil {
		file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	return replaceFile(file.Name(), path)
}

func readIndex(kind, key string) (string, error) {
	path, err := indexPath(kind, key)
	if err != nil {
		return "", err
	}
	content, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return string(content), nil
}

func IndexJob(id, cwd string) error {
	abs, err := filepath.Abs(cwd)
	if err != nil {
		return err
	}
	return publish(func() error { return writeIndex("jobs", id, cwd) },
		func(sel Selection) error { return catalogPublishPath(sel, id, abs) })
}

func LookupJob(id string) (string, error) {
	if sel, err := readSelection(); err != nil {
		return "", err
	} else if sel.Catalogued() {
		cwd, _, err := catalogLookupJob(sel, id)
		return cwd, err
	}
	path, err := indexPath("jobs", id)
	if err != nil {
		return "", err
	}
	entry, err := readJobIndexFile(path)
	return entry.CWD, err
}

func decodeJobIndex(data []byte) (IndexedJob, error) {
	if !bytes.HasPrefix(bytes.TrimSpace(data), []byte("{")) {
		return IndexedJob{CWD: string(data)}, nil
	}
	var entry IndexedJob
	if err := json.Unmarshal(data, &entry); err != nil {
		return entry, fmt.Errorf("decode job index entry: %w", err)
	}
	if err := ValidateID(entry.ID); err != nil {
		return entry, fmt.Errorf("decode job index entry: %w", err)
	}
	return entry, nil
}

func IndexSession(agent, session, cwd string) error {
	abs, err := filepath.Abs(cwd)
	if err != nil {
		return err
	}
	return publish(func() error { return writeIndex("sessions", agent+"\x00"+session, cwd) },
		func(sel Selection) error { return catalogPublishSessionAlias(sel, agent, session, abs) })
}

// sessionAlias is the directory the session index names for agent's session.
func sessionAlias(agent, session string) (string, error) {
	if sel, err := readSelection(); err != nil {
		return "", err
	} else if sel.Catalogued() {
		c, err := catalogReader(sel)
		if err != nil {
			return "", err
		}
		var cwd string
		err = c.Read(func(tx *sql.Tx) error {
			err := tx.QueryRow("SELECT cwd FROM session_alias WHERE key = ?", sessionAliasKey(agent, session)).Scan(&cwd)
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return err
		})
		return cwd, err
	}
	return readIndex("sessions", agent+"\x00"+session)
}

func LookupSession(agent, session string) (string, error) {
	if sel, err := readSelection(); err != nil {
		return "", err
	} else if sel.Catalogued() {
		return catalogLookupSession(sel, agent, session)
	}
	cwd, err := readIndex("sessions", agent+"\x00"+session)
	if err != nil || cwd != "" {
		return cwd, err
	}
	entries, err := IndexedJobs()
	if err != nil {
		return "", err
	}
	var latest IndexedJob
	for _, entry := range entries {
		if entry.ID != "" && entry.Agent == agent && entry.AgentSession == session &&
			(latest.ID == "" || entry.StartedAt.After(latest.StartedAt) || entry.StartedAt.Equal(latest.StartedAt) && entry.ID > latest.ID) {
			latest = entry
		}
	}
	return latest.CWD, nil
}

// SessionAgents names the agents whose earlier jobs hold session: from the
// per-user index, and from the jobs in cwd when it is given. A resume that
// names no agent takes the one agent found.
func SessionAgents(session, cwd string, agents []string) ([]string, error) {
	found := map[string]bool{}
	for _, name := range agents {
		dir, err := LookupSession(name, session)
		if err != nil {
			return nil, err
		}
		if dir != "" {
			found[name] = true
		}
	}
	if cwd != "" {
		store := NewStore(cwd)
		ids, err := store.ListIDs()
		if err != nil {
			return nil, err
		}
		for _, id := range ids {
			job, err := store.Load(id)
			if err == nil && job.Session() == session && job.Spec.Agent != "" {
				found[job.Spec.Agent] = true
			}
		}
	}
	var out []string
	for _, name := range agents {
		if found[name] {
			out = append(out, name)
		}
	}
	return out, nil
}

// IndexedDirectories returns distinct job directories without depending on the
// hashed index filenames, including legacy path-only entries.
func IndexedDirectories() ([]string, error) {
	entries, err := IndexedJobs()
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var dirs []string
	for _, entry := range entries {
		cwd := entry.CWD
		if cwd != "" && !seen[cwd] {
			seen[cwd] = true
			dirs = append(dirs, cwd)
		}
	}
	return dirs, nil
}

func (s Store) ListIDs() ([]string, error) {
	ids, _, err := s.ListIDsWithSymlinks()
	return ids, err
}

// ListIDsWithSymlinks returns directory job IDs (identical to ListIDs) along
// with any symlinked valid job-ID entries that Load can still follow.
func (s Store) ListIDsWithSymlinks() ([]string, []string, error) {
	if s.absent {
		return nil, nil, nil
	}
	seen := map[string]bool{}
	var ids []string
	var symlinks []string
	for _, root := range s.roots() {
		if root == "" {
			continue
		}
		entries, err := os.ReadDir(root)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, nil, fmt.Errorf("list jobs: %w", err)
		}
		for _, entry := range entries {
			id := entry.Name()
			if ValidateID(id) != nil {
				continue
			}
			if entry.IsDir() {
				if !seen[id] {
					ids = append(ids, id)
					seen[id] = true
				}
			} else if entry.Type()&os.ModeSymlink != 0 {
				symlinks = append(symlinks, id)
			}
		}
	}
	sort.Strings(ids)
	return ids, symlinks, nil
}
