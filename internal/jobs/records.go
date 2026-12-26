package jobs

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"
)

func recordsRoot() (string, error) {
	root, err := stateRoot()
	if err != nil {
		return "", err
	}
	return filepath.Join(root, "records"), nil
}

// Keep the .peeragent/jobs suffix so workspace-write Codex grants only this job.
func checkoutJobs(root, top string) string {
	return filepath.Join(root, checkoutKey(top), ".peeragent", "jobs")
}

func checkoutKey(top string) string {
	return sha256Hex(filepath.Clean(top))
}

// StoreResolver caches Store instances and the existing records bucket set for
// a single listing or multi-job operation, avoiding repeated directory probes
// and ancestor walks across hundreds or thousands of jobs.
type StoreResolver struct {
	mu         sync.RWMutex
	recordsDir string
	hasRecords bool
	buckets    map[string]bool
	stores     map[string]Store
}

func NewStoreResolver() *StoreResolver {
	r := &StoreResolver{stores: map[string]Store{}}
	root, err := recordsRoot()
	if err == nil {
		r.recordsDir = root
		r.hasRecords = true
		if entries, readErr := os.ReadDir(root); readErr == nil {
			buckets := make(map[string]bool, len(entries))
			for _, e := range entries {
				if e.IsDir() && indexFileName(e.Name()) {
					buckets[e.Name()] = true
				}
			}
			r.buckets = buckets
		} else if os.IsNotExist(readErr) {
			r.buckets = map[string]bool{}
		}
	}
	return r
}

func (r *StoreResolver) Store(cwd string) Store {
	if r == nil {
		return NewStore(cwd)
	}
	r.mu.RLock()
	st, ok := r.stores[cwd]
	r.mu.RUnlock()
	if ok {
		return st
	}
	st = newStore(cwd, r.recordsDir, r.buckets, r.hasRecords)
	r.mu.Lock()
	r.stores[cwd] = st
	r.mu.Unlock()
	return st
}

func (s Store) worktreeIndex() string {
	return filepath.Join(s.records, "worktrees", checkoutKey(s.commonDir))
}

// Linked says the store's checkout is a linked worktree, beside its repository's main one.
func (s Store) Linked() bool {
	return s.commonDir != "" && s.gitRoot != "" && filepath.Dir(filepath.Dir(s.gitRoot)) != s.commonDir
}

// RemovedWorktrees adds retired checkouts to their repository's listing
// while keeping live worktree listings separate.
func (s Store) RemovedWorktrees() ([]string, error) {
	if s.records == "" || s.commonDir == "" {
		return nil, nil
	}
	indexDir := s.worktreeIndex()
	entries, err := os.ReadDir(indexDir)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.Type().IsRegular() && indexFileName(entry.Name()) {
			names = append(names, entry.Name())
		}
	}
	if len(names) == 0 {
		return nil, nil
	}
	check := func(name string) (string, error) {
		data, err := os.ReadFile(filepath.Join(indexDir, name))
		if os.IsNotExist(err) {
			return "", nil
		}
		if err != nil {
			return "", err
		}
		dir := string(data)
		if filepath.IsAbs(dir) && checkoutKey(dir) == name {
			if _, err := os.Stat(dir); os.IsNotExist(err) {
				return dir, nil
			}
		}
		return "", nil
	}
	if len(names) < 16 {
		var dirs []string
		for _, name := range names {
			dir, err := check(name)
			if err != nil {
				return nil, err
			}
			if dir != "" {
				dirs = append(dirs, dir)
			}
		}
		return dirs, nil
	}
	results := make([]string, len(names))
	errs := make([]error, len(names))
	workers := ioWorkers(len(names))
	var next atomic.Int64
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				idx := int(next.Add(1) - 1)
				if idx >= len(names) {
					return
				}
				results[idx], errs[idx] = check(names[idx])
			}
		}()
	}
	wg.Wait()
	var dirs []string
	for i := range names {
		if errs[i] != nil {
			return nil, errs[i]
		}
		if results[i] != "" {
			dirs = append(dirs, results[i])
		}
	}
	return dirs, nil
}

func removedCheckoutStore(cwd string, local Store) Store {
	root, err := recordsRoot()
	if err != nil {
		return local
	}
	for dir := filepath.Clean(cwd); ; dir = filepath.Dir(dir) {
		path := checkoutJobs(root, dir)
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			return Store{Root: path, legacyRoot: local.Root, records: root}
		}
		if dir == filepath.Dir(dir) {
			return local
		}
	}
}

func removedCheckoutStoreWithBuckets(cwd string, local Store, root string, buckets map[string]bool) Store {
	if root == "" {
		return Store{Root: local.Root, absent: true}
	}
	if buckets == nil {
		return removedCheckoutStore(cwd, local)
	}
	for dir := filepath.Clean(cwd); ; dir = filepath.Dir(dir) {
		if buckets[checkoutKey(dir)] {
			path := checkoutJobs(root, dir)
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				return Store{Root: path, legacyRoot: local.Root, records: root}
			}
		}
		if dir == filepath.Dir(dir) {
			return Store{Root: local.Root, absent: true}
		}
	}
}

// Only consider terminal records in owned buckets. Never follow directory
// symlinks or prune the old worktree stores, which may have live writers.
func pruneRecords(root string, now time.Time) error {
	age := resultRetention
	if raw := os.Getenv("PEERAGENT_JOB_RETENTION"); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil || d <= 0 {
			return fmt.Errorf("PEERAGENT_JOB_RETENTION must be a positive duration, got %q", raw)
		}
		age = d
	}
	buckets, err := os.ReadDir(root)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, bucket := range buckets {
		if !bucket.IsDir() || !indexFileName(bucket.Name()) {
			continue
		}
		base := filepath.Join(root, bucket.Name())
		dir := filepath.Join(base, ".peeragent", "jobs")
		for _, path := range []string{filepath.Dir(dir), dir} {
			info, err := os.Lstat(path)
			if err != nil && !os.IsNotExist(err) {
				return err
			}
			if err == nil && !info.IsDir() {
				return fmt.Errorf("unexpected record path %s", path)
			}
		}
		store := Store{Root: dir}
		ids, err := store.ListIDs()
		if err != nil {
			return err
		}
		for _, id := range ids {
			path := filepath.Join(dir, id)
			info, err := os.Stat(filepath.Join(path, "job.json"))
			if os.IsNotExist(err) {
				continue
			}
			if err != nil {
				return err
			}
			if !info.ModTime().Before(now.Add(-age)) {
				continue
			}
			job, err := store.Load(id)
			if err != nil || job.ID != id || !IsTerminalStatus(job.Status) || !job.UpdatedAt.Before(now.Add(-age)) {
				continue
			}
			// A parked turn nobody resumed or canceled is still wanted.
			if end, err := store.DeriveTurnEnd(job); err != nil || end != nil && end.Kind == TurnSuspended {
				if claim, err := store.ReadResumeClaim(id); err != nil || claim == nil {
					continue
				}
			}
			if err := os.RemoveAll(path); err != nil {
				return err
			}
		}
	}
	return nil
}
