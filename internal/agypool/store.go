package agypool

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/nklisch/peeragent/internal/gemini"
	"github.com/nklisch/peeragent/internal/jobs"
)

// RootEnv overrides where the pool lives.
const RootEnv = "PEERAGENT_AGY_POOL_DIR"

// eventsKept is how many lines events.jsonl keeps.
const eventsKept = 500

// quotaHistoryMaxBytes bounds quota-history.jsonl; when an append pushes it
// past this limit, oldest entries are dropped to half the cap.
var quotaHistoryMaxBytes int64 = 4 << 20

// QuotaHistoryEntry is one line in quota-history.jsonl beside quota.json:
// every quota reading of both windows, kept to measure the 5-hour-to-weekly
// ratio, priming cost, and window behaviour.
type QuotaHistoryEntry struct {
	At      time.Time `json:"at"`
	Account string    `json:"account"`
	Group   string    `json:"group"`
	Source  string    `json:"source,omitempty"`
	Windows []Window  `json:"windows"`
}

// Store keeps the pool's files under Root: pool.json (the accounts),
// state.json (what jobs learned), events.jsonl (recent events), pool.lock,
// and each account's folder under accounts/. Files are 0600 and folders 0700.
type Store struct{ Root string }

// DefaultRoot is <user config dir>/peeragent/agy-pool, or RootEnv.
func DefaultRoot() (string, error) {
	if root := os.Getenv(RootEnv); root != "" {
		return filepath.Abs(root)
	}
	base, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("find the account pool: %w", err)
	}
	return filepath.Join(base, "peeragent", "agy-pool"), nil
}

// Open returns the store at the default root.
func Open() (Store, error) {
	root, err := DefaultRoot()
	return Store{Root: root}, err
}

func (s Store) path(name string) string { return filepath.Join(s.Root, name) }

// AccountDir is the account's folder, passed to agy as --gemini-dir.
func (s Store) AccountDir(name string) string { return filepath.Join(s.Root, "accounts", name) }

// Load reads the pool under pool.lock, so pool.json and state.json come from
// one update. A missing pool is an empty one.
func (s Store) Load() (Config, State, error) {
	if _, err := os.Stat(s.Root); errors.Is(err, fs.ErrNotExist) {
		return Config{}, State{}, nil
	}
	var cfg Config
	var st State
	err := jobs.WithFileLock(s.path("pool.lock"), func() error {
		var err error
		cfg, st, err = s.load()
		return err
	})
	return cfg, st, err
}

// LoadReadOnly reads pool.json, state.json, quota.json and prime.json without
// opening or creating pool.lock, so it never writes to the store.
func (s Store) LoadReadOnly() (Config, State, error) {
	if _, err := os.Stat(s.Root); errors.Is(err, fs.ErrNotExist) {
		return Config{}, State{}, nil
	}
	return s.load()
}

// load reads the pool's files; the caller holds pool.lock (or reads read-only).
func (s Store) load() (Config, State, error) {
	var cfg Config
	var st State
	if err := readJSON(s.path("pool.json"), &cfg); err != nil {
		return cfg, st, err
	}
	if err := readJSON(s.path("state.json"), &st); err != nil {
		return cfg, st, err
	}
	var quota quotaFile
	if err := readJSON(s.path("quota.json"), &quota); err != nil {
		return cfg, st, err
	}
	st = quota.overlay(st)
	var prime primeFile
	primeExists := true
	if err := readJSON(s.path("prime.json"), &prime); err != nil {
		return cfg, st, err
	}
	if _, err := os.Stat(s.path("prime.json")); errors.Is(err, fs.ErrNotExist) {
		primeExists = false
	}
	if primeExists {
		// prime.json is the authority once present, even when empty.
		for name, acc := range st.Accounts {
			for group, gs := range acc.Groups {
				if gs.Prime != nil {
					gs.Prime = nil
					acc.Groups[group] = gs
				}
			}
			st.Accounts[name] = acc
		}
	}
	return cfg, prime.overlay(st), nil
}

// quotaFile is quota.json: what the pool read of quota from agy, kept apart
// from state.json so that a peeragent from before quota reading, still
// running a job, cannot drop it when it rewrites state.json. It is written
// with state.json under pool.lock and is the authority for these fields.
type quotaFile struct {
	Accounts map[string]quotaAccount `json:"accounts,omitempty"`
}

type quotaAccount struct {
	AskedAt  time.Time             `json:"asked_at,omitzero"`
	ProbedAt time.Time             `json:"probed_at,omitzero"`
	Probing  time.Time             `json:"probing,omitzero"`
	Banked   int                   `json:"banked_resets,omitempty"`
	Groups   map[string]quotaGroup `json:"groups,omitempty"`
}

type quotaGroup struct {
	Quota      *Quota       `json:"quota,omitempty"`
	NewestRead time.Time    `json:"newest_read,omitzero"`
	// Prime is read only when migrating a quota.json written by 8b2ab76;
	// current binaries write priming records exclusively to prime.json.
	Prime *PrimeRecord `json:"prime,omitempty"`
}

// quotaOf takes the quota fields out of st.
func quotaOf(st State) quotaFile {
	out := quotaFile{Accounts: map[string]quotaAccount{}}
	for name, account := range st.Accounts {
		q := quotaAccount{AskedAt: account.QuotaAskedAt, ProbedAt: account.QuotaProbedAt, Probing: account.QuotaProbing, Banked: account.BankedResets, Groups: map[string]quotaGroup{}}
		for group, state := range account.Groups {
			if state.Quota != nil || !state.NewestRead.IsZero() {
				q.Groups[group] = quotaGroup{Quota: state.Quota, NewestRead: state.NewestRead}
			}
		}
		if len(q.Groups) == 0 {
			q.Groups = nil
		}
		if q.AskedAt.IsZero() && q.ProbedAt.IsZero() && q.Probing.IsZero() && q.Banked == 0 && q.Groups == nil {
			continue
		}
		out.Accounts[name] = q
	}
	return out
}

// primeFile is prime.json: priming execution records kept in their own file
// that no older peeragent binary rewrites when updating state.json or
// quota.json.
type primeFile struct {
	Accounts map[string]primeAccount `json:"accounts,omitempty"`
}

type primeAccount struct {
	Groups map[string]*PrimeRecord `json:"groups,omitempty"`
}

// primeOf takes the priming records out of st.
func primeOf(st State) primeFile {
	out := primeFile{Accounts: map[string]primeAccount{}}
	for name, account := range st.Accounts {
		groups := map[string]*PrimeRecord{}
		for group, state := range account.Groups {
			if state.Prime != nil && !state.Prime.empty() {
				groups[group] = state.Prime.clone()
			}
		}
		if len(groups) > 0 {
			out.Accounts[name] = primeAccount{Groups: groups}
		}
	}
	return out
}

// overlay puts prime.json's priming records into st; prime.json is the
// authority for PrimeRecord.
func (p primeFile) overlay(st State) State {
	if len(p.Accounts) == 0 {
		return st
	}
	if st.Accounts == nil {
		st.Accounts = map[string]AccountState{}
	}
	for name, acc := range p.Accounts {
		account := st.account(name)
		for group, record := range acc.Groups {
			if record == nil || record.empty() {
				continue
			}
			gs := account.Groups[group]
			gs.Prime = record.clone()
			account.Groups[group] = gs
		}
		st.Accounts[name] = account
	}
	return st
}

// overlay puts the quota fields of q into st. Each stamp keeps the later of
// the two files' and each group the newer reading: a peeragent that read
// quota before quota.json existed writes its readings to state.json alone.
func (q quotaFile) overlay(st State) State {
	if len(q.Accounts) == 0 {
		return st
	}
	if st.Accounts == nil {
		st.Accounts = map[string]AccountState{}
	}
	later := func(a, b time.Time) time.Time {
		if b.After(a) {
			return b
		}
		return a
	}
	for name, quota := range q.Accounts {
		account := st.account(name)
		account.QuotaAskedAt = later(account.QuotaAskedAt, quota.AskedAt)
		account.QuotaProbedAt = later(account.QuotaProbedAt, quota.ProbedAt)
		account.QuotaProbing = later(account.QuotaProbing, quota.Probing)
		newest := false
		for group, g := range quota.Groups {
			state := account.Groups[group]
			if state.Quota == nil || len(state.Quota.Windows) == 0 || g.Quota != nil && !state.Quota.ReadAt.After(g.Quota.ReadAt) {
				state.Quota, newest = g.Quota, true
			}
			state.NewestRead = later(state.NewestRead, g.NewestRead)
			if g.Prime != nil {
				state.Prime = g.Prime.clone()
			}
			account.Groups[group] = state
		}
		if newest {
			account.BankedResets = quota.Banked
		}
		st.Accounts[name] = account
	}
	return st
}

// Configured reports whether the pool has any account. With none, Gemini
// jobs run on agy's own default sign-in.
func (s Store) Configured() (bool, error) {
	cfg, _, err := s.Load()
	return len(cfg.Accounts) > 0, err
}

func readJSON(path string, into any) error {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, into); err != nil {
		return fmt.Errorf("read %s: %w", path, err)
	}
	return nil
}

// Update changes the pool under pool.lock. fn sees the files as they are and
// returns the events to append; pool.json and state.json are each written
// atomically when they changed, with lapsed holds and cooldowns dropped.
// state.json is written first: pool.json is the commit point, so an account
// it names already has its state (a sign-in block, say), and state for an
// account pool.json does not name is dropped by the next update.
func (s Store) Update(now time.Time, fn func(cfg *Config, st *State) ([]Event, error)) error {
	if err := os.MkdirAll(s.Root, 0o700); err != nil {
		return err
	}
	return jobs.WithFileLock(s.path("pool.lock"), func() error {
		cfg, st, err := s.load()
		if err != nil {
			return err
		}
		before, _ := json.Marshal(cfg)
		beforeState, _ := json.Marshal(st)
		beforeQuota, _ := json.Marshal(quotaOf(st))
		beforePrime, _ := json.Marshal(primeOf(st))
		beforeReads := quotaReadStamps(st)
		events, err := fn(&cfg, &st)
		if err != nil {
			return err
		}
		history := newQuotaHistory(beforeReads, st)
		st = Tidy(cfg, st, now)
		if after, _ := json.Marshal(primeOf(st)); !bytes.Equal(beforePrime, after) {
			if err := writeJSON(s.path("prime.json"), primeOf(st)); err != nil {
				return err
			}
		}
		if after, _ := json.Marshal(quotaOf(st)); !bytes.Equal(beforeQuota, after) {
			if err := writeJSON(s.path("quota.json"), quotaOf(st)); err != nil {
				return err
			}
		}
		if err := s.appendQuotaHistory(history); err != nil {
			return err
		}
		if after, _ := json.Marshal(st); !bytes.Equal(beforeState, after) {
			if err := writeJSON(s.path("state.json"), st); err != nil {
				return err
			}
		}
		if after, _ := json.Marshal(cfg); !bytes.Equal(before, after) {
			if err := writeJSON(s.path("pool.json"), cfg); err != nil {
				return err
			}
		}
		prior, err := s.appendEvents(events)
		if err != nil {
			return err
		}
		notify(cfg, prior, events)
		return nil
	})
}

func writeJSON(path string, value any) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	return jobs.AtomicWriteFile(path, append(data, '\n'), 0o600)
}

// appendEvents adds lines to events.jsonl and keeps the last eventsKept. It
// returns the events that were there before, which notifications read.
func (s Store) appendEvents(events []Event) ([]Event, error) {
	if len(events) == 0 {
		return nil, nil
	}
	path := s.path("events.jsonl")
	old, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	lines := bytes.Split(bytes.TrimRight(old, "\n"), []byte("\n"))
	if len(old) == 0 {
		lines = nil
	}
	prior := make([]Event, 0, len(lines))
	for _, line := range lines {
		var event Event
		if json.Unmarshal(line, &event) == nil {
			prior = append(prior, event)
		}
	}
	for _, event := range events {
		line, err := json.Marshal(event)
		if err != nil {
			return nil, err
		}
		lines = append(lines, line)
	}
	if len(lines) > eventsKept {
		lines = lines[len(lines)-eventsKept:]
	}
	return prior, jobs.AtomicWriteFile(path, append(bytes.Join(lines, []byte("\n")), '\n'), 0o600)
}

// Events returns the recent events, oldest first.
func (s Store) Events() ([]Event, error) {
	file, err := os.Open(s.path("events.jsonl"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer file.Close()
	var events []Event
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)
	for scanner.Scan() {
		var event Event
		if json.Unmarshal(scanner.Bytes(), &event) == nil {
			events = append(events, event)
		}
	}
	return events, scanner.Err()
}

type accountGroupKey struct{ account, group string }

func quotaReadStamps(st State) map[accountGroupKey]time.Time {
	out := map[accountGroupKey]time.Time{}
	for name, acc := range st.Accounts {
		for group, gs := range acc.Groups {
			if gs.Quota != nil && !gs.Quota.ReadAt.IsZero() {
				out[accountGroupKey{name, group}] = gs.Quota.ReadAt
			}
		}
	}
	return out
}

func newQuotaHistory(before map[accountGroupKey]time.Time, after State) []QuotaHistoryEntry {
	var out []QuotaHistoryEntry
	for name, acc := range after.Accounts {
		for group, gs := range acc.Groups {
			if gs.Quota == nil || len(gs.Quota.Windows) == 0 || gs.Quota.ReadAt.IsZero() {
				continue
			}
			prev := before[accountGroupKey{name, group}]
			if !prev.IsZero() && !gs.Quota.ReadAt.After(prev) {
				continue
			}
			out = append(out, QuotaHistoryEntry{
				At:      gs.Quota.ReadAt.UTC(),
				Account: name,
				Group:   group,
				Source:  gs.Quota.Source,
				Windows: slices.Clone(gs.Quota.Windows),
			})
		}
	}
	slices.SortFunc(out, func(a, b QuotaHistoryEntry) int {
		if c := a.At.Compare(b.At); c != 0 {
			return c
		}
		if c := strings.Compare(a.Account, b.Account); c != 0 {
			return c
		}
		return strings.Compare(a.Group, b.Group)
	})
	return out
}

// appendQuotaHistory appends new quota readings to quota-history.jsonl beside
// quota.json, trimming oldest lines when the file exceeds quotaHistoryMaxBytes.
func (s Store) appendQuotaHistory(entries []QuotaHistoryEntry) error {
	if len(entries) == 0 {
		return nil
	}
	var buf bytes.Buffer
	for _, entry := range entries {
		line, err := json.Marshal(entry)
		if err != nil {
			return err
		}
		buf.Write(line)
		buf.WriteByte('\n')
	}
	path := s.path("quota-history.jsonl")
	file, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, writeErr := file.Write(buf.Bytes())
	info, statErr := file.Stat()
	closeErr := file.Close()
	if writeErr != nil {
		return writeErr
	}
	if closeErr != nil {
		return closeErr
	}
	if statErr != nil || quotaHistoryMaxBytes <= 0 || info.Size() <= quotaHistoryMaxBytes {
		return nil
	}
	return trimJSONL(path, quotaHistoryMaxBytes/2)
}

func trimJSONL(path string, targetBytes int64) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	lines := bytes.Split(bytes.TrimRight(data, "\n"), []byte("\n"))
	if len(lines) <= 1 {
		return nil
	}
	var kept [][]byte
	var total int64
	for i := len(lines) - 1; i >= 0; i-- {
		lineBytes := int64(len(lines[i]) + 1)
		if len(kept) > 0 && total+lineBytes > targetBytes {
			break
		}
		kept = append(kept, lines[i])
		total += lineBytes
	}
	slices.Reverse(kept)
	return jobs.AtomicWriteFile(path, append(bytes.Join(kept, []byte("\n")), '\n'), 0o600)
}

// QuotaHistory returns the recorded quota readings, oldest first.
func (s Store) QuotaHistory() ([]QuotaHistoryEntry, error) {
	file, err := os.Open(s.path("quota-history.jsonl"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer file.Close()
	var entries []QuotaHistoryEntry
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)
	for scanner.Scan() {
		var entry QuotaHistoryEntry
		if json.Unmarshal(scanner.Bytes(), &entry) == nil {
			entries = append(entries, entry)
		}
	}
	return entries, scanner.Err()
}

// Prepare makes the account's folder ready for agy: the folders (0700), the
// sign-in kind agy reads before its first start, and `config` linked to the
// user's ~/.gemini/config so pool jobs see the hooks, plugins, skills and MCP
// servers the desktop's jobs see. It runs again harmlessly. It never opens
// agy's credential.
func (s Store) Prepare(name string) error {
	if !ValidName(name) {
		return fmt.Errorf("account name %q: use letters, digits and . _ @ + -, starting with a letter or digit", name)
	}
	return s.prepareDir(s.AccountDir(name))
}

// PrepareNew makes a folder for an account not yet named: it is signed in
// first, and named by the account it turns out to be (Adopt), or discarded.
func (s Store) PrepareNew() (string, error) {
	var suffix [6]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return "", err
	}
	dir := filepath.Join(s.Root, "accounts", ".new-"+hex.EncodeToString(suffix[:]))
	return dir, s.prepareDir(dir)
}

// Adopt makes a folder from PrepareNew the named account's folder.
func (s Store) Adopt(dir, name string) error {
	if !ValidName(name) {
		return fmt.Errorf("account name %q is not valid", name)
	}
	if _, err := os.Lstat(s.AccountDir(name)); err == nil {
		return fmt.Errorf("a folder for %s is already there (%s)", name, s.AccountDir(name))
	}
	return os.Rename(dir, s.AccountDir(name))
}

// Discard deletes a folder from PrepareNew, with whatever sign-in is in it.
func (s Store) Discard(dir string) error {
	if filepath.Dir(dir) != filepath.Join(s.Root, "accounts") || !strings.HasPrefix(filepath.Base(dir), ".new-") {
		return fmt.Errorf("%s is not a new account's folder", dir)
	}
	return removeAccountDir(dir)
}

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

// linkUserConfig makes <dir>/config a link to ~/.gemini/config. An empty
// folder agy made in its place is replaced; one with content is left alone.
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
			// A folder with content: keep it.
			return nil
		}
	}
	if err := os.Symlink(target, link); err != nil {
		if runtime.GOOS != "windows" {
			return fmt.Errorf("link %s to %s: %w", link, target, err)
		}
		// A directory symlink needs elevation or Developer Mode on Windows;
		// a junction needs neither.
		if out, err := exec.Command("cmd", "/c", "mklink", "/J", link, target).CombinedOutput(); err != nil {
			return fmt.Errorf("link %s to %s: %v: %s", link, target, err, bytes.TrimSpace(out))
		}
	}
	return nil
}

// RemoveFolder deletes the account's folder, with its sign-in and every
// conversation in it. The config link is removed first and never followed.
func (s Store) RemoveFolder(name string) error {
	if !ValidName(name) {
		return fmt.Errorf("account name %q is not valid", name)
	}
	return removeAccountDir(s.AccountDir(name))
}

func removeAccountDir(dir string) error {
	if err := os.Remove(filepath.Join(dir, "config")); err != nil && !errors.Is(err, fs.ErrNotExist) {
		if info, statErr := os.Lstat(filepath.Join(dir, "config")); statErr == nil && info.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
			return fmt.Errorf("remove the config link in %s: %w", dir, err)
		}
	}
	return os.RemoveAll(dir)
}
