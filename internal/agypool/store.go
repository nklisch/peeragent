package agypool

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"time"

	"github.com/nklisch/peeragent/internal/accountpool"
	"github.com/nklisch/peeragent/internal/gemini"
	"github.com/nklisch/peeragent/internal/jobs"
)

// RootEnv overrides where the pool lives.
const RootEnv = "PEERAGENT_AGY_POOL_DIR"

// Store keeps the Antigravity pool's files under Root.
type Store struct {
	Root string
	// Wait is how long this store's callers wait for a busy pool.
	Wait accountpool.LockWait
}

func (s Store) base() accountpool.Store {
	return accountpool.Store{Root: s.Root, Spec: Spec, Wait: s.Wait}
}

// DefaultRoot is <user config dir>/peeragent/agy-pool, or RootEnv.
func DefaultRoot() (string, error) { return accountpool.DefaultRoot(Spec) }

// Open returns the store at the default root.
func Open() (Store, error) {
	root, err := DefaultRoot()
	return Store{Root: root}, err
}

// ForLaunch is the store as a job launching under ctx uses it: it waits out a
// busy pool instead of failing the job.
func (s Store) ForLaunch(ctx context.Context) Store {
	s.Wait = accountpool.LaunchWait(ctx)
	return s
}

// AccountDir is the account's folder, passed to agy as --gemini-dir.
func (s Store) AccountDir(name string) string { return s.base().ManagedAccountDir(name) }

// Load reads one consistent view of the pool.
func (s Store) Load() (Config, State, error) { return s.base().Load() }

// LoadReadOnly reads pool files without taking pool.lock.
func (s Store) LoadReadOnly() (Config, State, error) { return s.base().LoadReadOnly() }

// Configured reports whether the pool has any account.
func (s Store) Configured() (bool, error) { return s.base().Configured() }

// Update changes the pool under pool.lock.
func (s Store) Update(now time.Time, fn func(cfg *Config, st *State) ([]Event, error)) error {
	return s.base().Update(now, fn)
}

// Events returns the recent events, oldest first.
func (s Store) Events() ([]Event, error) { return s.base().Events() }

// QuotaHistory returns the recorded quota readings, oldest first.
func (s Store) QuotaHistory() ([]QuotaHistoryEntry, error) { return s.base().QuotaHistory() }

// Prepare makes the account's folder ready for agy.
func (s Store) Prepare(name string) error {
	if !ValidName(name) {
		return fmt.Errorf("account name %q: use letters, digits and . _ @ + -, starting with a letter or digit", name)
	}
	return s.prepareDir(s.AccountDir(name))
}

// PrepareNew makes a folder for an account not yet named.
func (s Store) PrepareNew() (string, error) {
	return s.base().PrepareNewDir(s.prepareDir)
}

// Adopt makes a folder from PrepareNew the named account's folder.
func (s Store) Adopt(dir, name string) error { return s.base().Adopt(dir, name) }

// Discard deletes a folder from PrepareNew.
func (s Store) Discard(dir string) error { return s.base().Discard(dir) }

func (s Store) prepareDir(dir string) error {
	for _, folder := range []string{s.Root, filepath.Dir(dir), dir, filepath.Join(dir, gemini.AppDataDir)} {
		if err := os.MkdirAll(folder, 0o700); err != nil {
			return err
		}
		if runtime.GOOS != "windows" {
			if err := os.Chmod(folder, 0o700); err != nil {
				return err
			}
		}
	}
	settings := filepath.Join(dir, gemini.AppDataDir, "settings.json")
	if _, err := os.Stat(settings); errors.Is(err, fs.ErrNotExist) {
		if err := jobs.AtomicWriteFile(settings, []byte(`{"auth":{"type":"oauth-personal"}}`+"\n"), 0o600); err != nil {
			return err
		}
	}
	return linkUserConfig(dir)
}

func linkUserConfig(dir string) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	target := filepath.Join(home, ".gemini", "config")
	if info, err := os.Stat(target); err != nil || !info.IsDir() {
		return nil
	}
	link := filepath.Join(dir, "config")
	if info, err := os.Lstat(link); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || info.Mode()&os.ModeIrregular != 0 {
			if current, err := os.Readlink(link); err == nil && filepath.Clean(current) == target {
				return nil
			}
			if err := os.Remove(link); err != nil {
				return err
			}
		} else if err := os.Remove(link); err != nil {
			return nil
		}
	}
	if err := os.Symlink(target, link); err != nil {
		if runtime.GOOS != "windows" {
			return fmt.Errorf("link %s to %s: %w", link, target, err)
		}
		if out, err := exec.Command("cmd", "/c", "mklink", "/J", link, target).CombinedOutput(); err != nil {
			return fmt.Errorf("link %s to %s: %v: %s", link, target, err, bytes.TrimSpace(out))
		}
	}
	return nil
}

// RemoveFolder deletes the account's folder. The config link is removed first.
func (s Store) RemoveFolder(name string) error {
	if !ValidName(name) {
		return fmt.Errorf("account name %q is not valid", name)
	}
	return removeAccountDir(s.AccountDir(name))
}

func writeJSON(path string, value any) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	return jobs.AtomicWriteFile(path, append(data, '\n'), 0o600)
}

func removeAccountDir(dir string) error {
	if err := os.Remove(filepath.Join(dir, "config")); err != nil && !errors.Is(err, fs.ErrNotExist) {
		if info, statErr := os.Lstat(filepath.Join(dir, "config")); statErr == nil && info.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
			return fmt.Errorf("remove the config link in %s: %w", dir, err)
		}
	}
	return os.RemoveAll(dir)
}
func (s Store) RecentHistory(name string) ([]QuotaHistoryEntry, error) {
	return s.base().RecentHistory(name)
}

func (s Store) RecentEvents(n int) ([]Event, error) { return s.base().RecentEvents(n) }
