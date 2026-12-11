package accountpool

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
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/nklisch/peeragent/internal/jobs"
)

const eventsKept = 500

var defaultQuotaHistoryMaxBytes int64 = 4 << 20

// QuotaHistoryEntry is one line in quota-history.jsonl beside quota.json.
type QuotaHistoryEntry struct {
	At      time.Time `json:"at"`
	Account string    `json:"account"`
	Group   string    `json:"group"`
	Source  string    `json:"source,omitempty"`
	Windows []Window  `json:"windows"`
}

// Store keeps a pool's files under Root: pool.json, state.json, quota.json,
// prime.json, events.jsonl, quota-history.jsonl, pool.lock, and pool-managed
// account folders under accounts/. Files are 0600 and folders 0700.
type Store struct {
	Root string
	Spec *Spec
}

// DefaultRoot returns <user config dir>/peeragent/<subdir>, or spec.RootEnv.
func DefaultRoot(spec *Spec) (string, error) {
	if spec != nil && spec.RootEnv != "" {
		if root := os.Getenv(spec.RootEnv); root != "" {
			return filepath.Abs(root)
		}
	}
	base, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("find the account pool: %w", err)
	}
	subdir := "pool"
	if spec != nil && spec.DefaultSubdir != "" {
		subdir = spec.DefaultSubdir
	}
	return filepath.Join(base, "peeragent", subdir), nil
}

func (s Store) now() time.Time { return time.Now().UTC() }

// Path returns a path beneath s.Root.
func (s Store) Path(name string) string { return filepath.Join(s.Root, name) }

// ManagedAccountDir is the pool-managed folder for account name.
func (s Store) ManagedAccountDir(name string) string {
	return filepath.Join(s.Root, "accounts", name)
}

// AccountDirFor returns account's external Home if configured, else its
// pool-managed folder.
func (s Store) AccountDirFor(cfg Config, name string) string {
	if acc, ok := cfg.Find(name); ok && acc.Home != "" {
		return acc.Home
	}
	return s.ManagedAccountDir(name)
}

// Load reads the pool under pool.lock. A missing pool is an empty one.
func (s Store) Load() (Config, State, error) {
	if _, err := os.Stat(s.Root); errors.Is(err, fs.ErrNotExist) {
		return Config{}, State{}, nil
	}
	var cfg Config
	var st State
	err := jobs.WithFileLock(s.Path("pool.lock"), func() error {
		var err error
		cfg, st, err = s.load()
		return err
	})
	return cfg, st, err
}

// LoadReadOnly reads the pool's files without opening or creating pool.lock.
func (s Store) LoadReadOnly() (Config, State, error) {
	if _, err := os.Stat(s.Root); errors.Is(err, fs.ErrNotExist) {
		return Config{}, State{}, nil
	}
	return s.load()
}

func (s Store) load() (Config, State, error) {
	var cfg Config
	var st State
	if err := readJSON(s.Path("pool.json"), &cfg); err != nil {
		return cfg, st, err
	}
	if err := readJSON(s.Path("state.json"), &st); err != nil {
		return cfg, st, err
	}
	var quota quotaFile
	if err := readJSON(s.Path("quota.json"), &quota); err != nil {
		return cfg, st, err
	}
	st = quota.overlay(st)
	var prime primeFile
	primeExists := true
	if err := readJSON(s.Path("prime.json"), &prime); err != nil {
		return cfg, st, err
	}
	if _, err := os.Stat(s.Path("prime.json")); errors.Is(err, fs.ErrNotExist) {
		primeExists = false
	}
	if primeExists {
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

type quotaFile struct {
	Accounts map[string]quotaAccount `json:"accounts,omitempty"`
}

type quotaAccount struct {
	AskedAt      time.Time             `json:"asked_at,omitzero"`
	ProbedAt     time.Time             `json:"probed_at,omitzero"`
	Probing      time.Time             `json:"probing,omitzero"`
	Banked       int                   `json:"banked_resets,omitempty"`
	ResetOptions *ResetOptions         `json:"reset_options,omitempty"`
	Groups       map[string]quotaGroup `json:"groups,omitempty"`
}

type quotaGroup struct {
	Quota      *Quota       `json:"quota,omitempty"`
	NewestRead time.Time    `json:"newest_read,omitzero"`
	Prime      *PrimeRecord `json:"prime,omitempty"`
}

func quotaOf(st State) quotaFile {
	out := quotaFile{Accounts: map[string]quotaAccount{}}
	for name, account := range st.Accounts {
		q := quotaAccount{
			AskedAt:      account.QuotaAskedAt,
			ProbedAt:     account.QuotaProbedAt,
			Probing:      account.QuotaProbing,
			Banked:       account.BankedResets,
			ResetOptions: account.ResetOptions.Clone(),
			Groups:       map[string]quotaGroup{},
		}
		for group, state := range account.Groups {
			if state.Quota != nil || !state.NewestRead.IsZero() {
				q.Groups[group] = quotaGroup{Quota: state.Quota, NewestRead: state.NewestRead}
			}
		}
		if len(q.Groups) == 0 {
			q.Groups = nil
		}
		if q.AskedAt.IsZero() && q.ProbedAt.IsZero() && q.Probing.IsZero() && q.Banked == 0 && q.ResetOptions == nil && q.Groups == nil {
			continue
		}
		out.Accounts[name] = q
	}
	return out
}

type primeFile struct {
	Accounts map[string]primeAccount `json:"accounts,omitempty"`
}

type primeAccount struct {
	Groups map[string]*PrimeRecord `json:"groups,omitempty"`
}

func primeOf(st State) primeFile {
	out := primeFile{Accounts: map[string]primeAccount{}}
	for name, account := range st.Accounts {
		groups := map[string]*PrimeRecord{}
		for group, state := range account.Groups {
			if state.Prime != nil && !state.Prime.Empty() {
				groups[group] = state.Prime.Clone()
			}
		}
		if len(groups) > 0 {
			out.Accounts[name] = primeAccount{Groups: groups}
		}
	}
	return out
}

func (p primeFile) overlay(st State) State {
	if len(p.Accounts) == 0 {
		return st
	}
	if st.Accounts == nil {
		st.Accounts = map[string]AccountState{}
	}
	for name, acc := range p.Accounts {
		account := st.Account(name)
		for group, record := range acc.Groups {
			if record == nil || record.Empty() {
				continue
			}
			gs := account.Groups[group]
			gs.Prime = record.Clone()
			account.Groups[group] = gs
		}
		st.Accounts[name] = account
	}
	return st
}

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
		account := st.Account(name)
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
				state.Prime = g.Prime.Clone()
			}
			account.Groups[group] = state
		}
		if newest {
			account.BankedResets = quota.Banked
			if quota.ResetOptions != nil {
				account.ResetOptions = quota.ResetOptions.Clone()
			}
		} else if quota.ResetOptions != nil && account.ResetOptions == nil {
			account.ResetOptions = quota.ResetOptions.Clone()
		}
		st.Accounts[name] = account
	}
	return st
}

// Configured reports whether the pool has any account.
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

// Update changes the pool under pool.lock.
func (s Store) Update(now time.Time, fn func(cfg *Config, st *State) ([]Event, error)) error {
	if err := os.MkdirAll(s.Root, 0o700); err != nil {
		return err
	}
	return jobs.WithFileLock(s.Path("pool.lock"), func() error {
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
		st = Tidy(s.Spec, cfg, st, now)
		if after, _ := json.Marshal(primeOf(st)); !bytes.Equal(beforePrime, after) {
			if err := writeJSON(s.Path("prime.json"), primeOf(st)); err != nil {
				return err
			}
		}
		if after, _ := json.Marshal(quotaOf(st)); !bytes.Equal(beforeQuota, after) {
			if err := writeJSON(s.Path("quota.json"), quotaOf(st)); err != nil {
				return err
			}
		}
		if err := s.appendQuotaHistory(history); err != nil {
			return err
		}
		if after, _ := json.Marshal(st); !bytes.Equal(beforeState, after) {
			if err := writeJSON(s.Path("state.json"), st); err != nil {
				return err
			}
		}
		if after, _ := json.Marshal(cfg); !bytes.Equal(before, after) {
			if err := writeJSON(s.Path("pool.json"), cfg); err != nil {
				return err
			}
		}
		prior, err := s.appendEvents(events)
		if err != nil {
			return err
		}
		Notify(s.Spec, cfg, prior, events)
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

func (s Store) appendEvents(events []Event) ([]Event, error) {
	if len(events) == 0 {
		return nil, nil
	}
	path := s.Path("events.jsonl")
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
	file, err := os.Open(s.Path("events.jsonl"))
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
	path := s.Path("quota-history.jsonl")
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
	maxBytes := s.Spec.historyMaxBytes()
	if statErr != nil || maxBytes <= 0 || info.Size() <= maxBytes {
		return nil
	}
	return trimJSONL(path, maxBytes/2)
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
	file, err := os.Open(s.Path("quota-history.jsonl"))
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

// PrepareNewDir allocates a staging path under accounts/.new-<rand> and calls prepareDir.
func (s Store) PrepareNewDir(prepareDir func(string) error) (string, error) {
	var suffix [6]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return "", err
	}
	dir := filepath.Join(s.Root, "accounts", ".new-"+hex.EncodeToString(suffix[:]))
	return dir, prepareDir(dir)
}

// Adopt moves a staging folder from PrepareNewDir to accounts/<name>.
func (s Store) Adopt(dir, name string) error {
	if !ValidName(name) {
		return fmt.Errorf("account name %q is not valid", name)
	}
	target := s.ManagedAccountDir(name)
	if _, err := os.Lstat(target); err == nil {
		return fmt.Errorf("a folder for %s is already there (%s)", name, target)
	}
	return os.Rename(dir, target)
}

// Discard deletes a staging folder from PrepareNewDir.
func (s Store) Discard(dir string) error {
	if filepath.Dir(dir) != filepath.Join(s.Root, "accounts") || !strings.HasPrefix(filepath.Base(dir), ".new-") {
		return fmt.Errorf("%s is not a new account's folder", dir)
	}
	return s.removeDir(dir)
}

func (s Store) removeDir(dir string) error {
	if s.Spec != nil && s.Spec.RemoveDir != nil {
		return s.Spec.RemoveDir(dir)
	}
	return os.RemoveAll(dir)
}

// Require checks that name exists in the pool.
func (s Store) Require(name string) error {
	cfg, _, err := s.Load()
	if err != nil {
		return err
	}
	if !cfg.Has(name) {
		return fmt.Errorf("the account pool has no account named %s; add it with `peeragent %s add`", name, s.Spec.CommandName)
	}
	return nil
}

// SetEnabled enables or disables an account.
func (s Store) SetEnabled(name string, enabled bool) (string, error) {
	kind, said := EventDisabled, "Disabled "+name
	if enabled {
		kind, said = EventEnabled, "Enabled "+name
	}
	now := s.now()
	return said, s.Update(now, func(cfg *Config, st *State) ([]Event, error) {
		for i := range cfg.Accounts {
			if cfg.Accounts[i].Name == name {
				cfg.Accounts[i].Enabled = enabled
				if enabled {
					*st = st.Clone()
					acc := st.Account(name)
					for group, gs := range acc.Groups {
						if gs.Prime != nil && (gs.Prime.Failures > 0 || gs.Prime.Error != "") {
							gs.Prime.Failures, gs.Prime.FailedAt, gs.Prime.Error = 0, time.Time{}, ""
							if gs.Prime.Empty() {
								gs.Prime = nil
							}
							acc.Groups[group] = gs
						}
					}
					st.Accounts[name] = acc
				}
				return []Event{{At: now, Kind: kind, Account: name, Text: said}}, nil
			}
		}
		return nil, fmt.Errorf("the account pool has no account named %s", name)
	})
}

// SetPriority sets an account's priority.
func (s Store) SetPriority(name string, priority int) (string, error) {
	said := fmt.Sprintf("%s now has priority %d (lower is taken first among equals)", name, priority)
	now := s.now()
	return said, s.Update(now, func(cfg *Config, _ *State) ([]Event, error) {
		for i := range cfg.Accounts {
			if cfg.Accounts[i].Name == name {
				cfg.Accounts[i].Priority = priority
				return []Event{{At: now, Kind: EventPriority, Account: name, Text: said}}, nil
			}
		}
		return nil, fmt.Errorf("the account pool has no account named %s", name)
	})
}

// SetThresholds updates an account's per-window stop and reserve thresholds
// (0-100%) in pool.json. Unspecified (nil) fields retain their existing values.
func (s Store) SetThresholds(name string, patch Thresholds) (string, error) {
	for _, pair := range []struct {
		label string
		val   *int
	}{
		{"stop_5h", patch.Stop5h},
		{"reserve_5h", patch.Reserve5h},
		{"stop_weekly", patch.StopWeekly},
		{"reserve_weekly", patch.ReserveWeekly},
	} {
		if pair.val != nil && (*pair.val < 0 || *pair.val > 100) {
			return "", fmt.Errorf("%s must be between 0 and 100", pair.label)
		}
	}
	now := s.now()
	var resolved ResolvedThresholds
	err := s.Update(now, func(cfg *Config, _ *State) ([]Event, error) {
		for i := range cfg.Accounts {
			if cfg.Accounts[i].Name == name {
				cur := cfg.Accounts[i].Thresholds
				if cur == nil {
					cur = &Thresholds{}
				}
				if patch.Stop5h != nil {
					v := *patch.Stop5h
					cur.Stop5h = &v
				}
				if patch.Reserve5h != nil {
					v := *patch.Reserve5h
					cur.Reserve5h = &v
				}
				if patch.StopWeekly != nil {
					v := *patch.StopWeekly
					cur.StopWeekly = &v
				}
				if patch.ReserveWeekly != nil {
					v := *patch.ReserveWeekly
					cur.ReserveWeekly = &v
				}
				cfg.Accounts[i].Thresholds = cur
				resolved = ResolveThresholds(s.Spec, cfg.Accounts[i])
				said := fmt.Sprintf("%s thresholds: 5-hour stop %d%% / reserve %d%%, weekly stop %d%% / reserve %d%%",
					name, resolved.Stop5h, resolved.Reserve5h, resolved.StopWeekly, resolved.ReserveWeekly)
				return []Event{{At: now, Kind: EventThresholds, Account: name, Text: said}}, nil
			}
		}
		return nil, fmt.Errorf("the account pool has no account named %s", name)
	})
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("Updated %s thresholds (5h stop %d%% / reserve %d%%, weekly stop %d%% / reserve %d%%)",
		name, resolved.Stop5h, resolved.Reserve5h, resolved.StopWeekly, resolved.ReserveWeekly), nil
}

// Remove takes the account out of the pool, refusing while a job runs on it,
// and deletes its pool-managed folder (never deleting an external Home folder).
// Returns externalHome=true when the account pointed to an external folder that
// was left untouched.
func (s Store) Remove(name string) (externalHome bool, err error) {
	now := s.now()
	err = s.Update(now, func(cfg *Config, st *State) ([]Event, error) {
		acc, ok := cfg.Find(name)
		if !ok {
			return nil, fmt.Errorf("the account pool has no account named %s", name)
		}
		externalHome = acc.Home != ""
		running, err := s.Spec.runningJobs()
		if err != nil {
			return nil, err
		}
		if jobs := running[name]; len(jobs) > 0 {
			var ids []string
			for _, job := range jobs {
				ids = append(ids, job.JobID)
			}
			return nil, fmt.Errorf("%s has running jobs (%s); wait for them or cancel them first", name, strings.Join(ids, ", "))
		}
		kept := cfg.Accounts[:0]
		for _, account := range cfg.Accounts {
			if account.Name != name {
				kept = append(kept, account)
			}
		}
		cfg.Accounts = kept
		delete(st.Accounts, name)
		return []Event{{At: now, Kind: EventRemoved, Account: name}}, nil
	})
	if err != nil {
		return externalHome, err
	}
	if externalHome {
		return true, nil
	}
	if !ValidName(name) {
		return false, fmt.Errorf("account name %q is not valid", name)
	}
	if err := s.removeDir(s.ManagedAccountDir(name)); err != nil {
		return false, fmt.Errorf("%s left the pool, but its folder could not be deleted: %w", name, err)
	}
	return false, nil
}

// Snapshot is the pool's status at now, with the jobs running on it.
func (s Store) Snapshot(now time.Time) (Status, error) {
	cfg, st, err := s.Load()
	if err != nil {
		return Status{}, err
	}
	running, err := s.Spec.runningJobs()
	if err != nil {
		return Status{}, err
	}
	status := View(s.Spec, cfg, st, running, now)
	status.Root = s.Root
	return status, nil
}

// KeepReadings records a quota reading and logs once each unknown model label.
func (s Store) KeepReadings(name string, readings Readings, source string, now time.Time) error {
	var prior []Event
	if len(readings.Unknown) > 0 {
		prior, _ = s.Events()
	}
	return s.Update(now, func(cfg *Config, st *State) ([]Event, error) {
		if !cfg.Has(name) {
			return nil, nil
		}
		*st = ApplyQuota(s.Spec, *st, name, readings, source, now)
		return UnknownModelEvents(s.Spec, prior, readings.Unknown, name, now), nil
	})
}

// ReleaseProbe clears an unused probe reservation.
func (s Store) ReleaseProbe(name string) error {
	return s.Update(s.now(), func(cfg *Config, st *State) ([]Event, error) {
		*st = st.Clone()
		account := st.Account(name)
		account.QuotaProbing = time.Time{}
		st.Accounts[name] = account
		return nil, nil
	})
}
