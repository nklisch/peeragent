package jobs

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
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
	return fmt.Sprintf("%x", sha256.Sum256([]byte(filepath.Clean(top))))
}

func (s Store) worktreeIndex() string {
	return filepath.Join(s.records, "worktrees", checkoutKey(s.commonDir))
}

// RemovedWorktrees adds retired checkouts to their repository's listing
// while keeping live worktree listings separate.
func (s Store) RemovedWorktrees() ([]string, error) {
	if s.records == "" || s.commonDir == "" {
		return nil, nil
	}
	entries, err := os.ReadDir(s.worktreeIndex())
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var dirs []string
	for _, entry := range entries {
		if !entry.Type().IsRegular() || !indexFileName(entry.Name()) {
			continue
		}
		data, err := os.ReadFile(filepath.Join(s.worktreeIndex(), entry.Name()))
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		dir := string(data)
		if filepath.IsAbs(dir) && checkoutKey(dir) == entry.Name() {
			if _, err := os.Stat(dir); os.IsNotExist(err) {
				dirs = append(dirs, dir)
			}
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
			if err := os.RemoveAll(path); err != nil {
				return err
			}
		}
	}
	return nil
}
