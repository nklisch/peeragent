package accountpool

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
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

// QuotaHistoryEntry is a sample of all windows for one account and group.
type QuotaHistoryEntry struct {
	At      time.Time `json:"at"`
	Account string    `json:"account"`
	Group   string    `json:"group"`
	Source  string    `json:"source,omitempty"`
	Windows []Window  `json:"windows"`
}

// Store keeps settings, job state and the pool database under Root.
type Store struct {
	Root string
	Spec *Spec
	Wait LockWait
}

// LockWait is how long a caller waits for a busy pool. The zero value is the
// usual few seconds, which suits a status or a command someone is watching.
type LockWait struct {
	ctx context.Context
	max time.Duration
}

// launchLockWait is generous because a launch has nothing else to do: failing
// it hands the whole job back to its caller.
const launchLockWait = 2 * time.Minute

// LaunchWait is the wait of a job choosing its account or recording how its
// run ended. It ends early when ctx does.
func LaunchWait(ctx context.Context) LockWait { return LockWait{ctx: ctx, max: launchLockWait} }

// Lock runs fn holding the lock file at path.
func (w LockWait) Lock(path string, fn func() error) error {
	if w.ctx == nil {
		return jobs.WithFileLock(path, fn)
	}
	return jobs.WithFileLockPatient(w.ctx, path, w.max, fn)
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

// Load reads one consistent view of the pool. A missing pool is an empty one.
// It takes pool.lock only when a writer is at work or the pool needs migrating.
func (s Store) Load() (Config, State, error) {
	if _, err := os.Stat(s.Root); errors.Is(err, fs.ErrNotExist) {
		return Config{}, State{}, nil
	}
	var cfg Config
	var st State
	read := func() (err error) {
		db, err := s.openDB(true)
		if err != nil {
			return err
		}
		defer db.Close()
		var version int
		if err = db.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
			return err
		}
		if version != 1 {
			return errors.New("the pool database needs migrating")
		}
		cfg, st, err = s.load(db)
		return err
	}
	for range 3 {
		if jobs.ReadWithoutLock(s.Path("pool.lock"), read) {
			return cfg, st, nil
		}
	}
	err := s.readRecords(func(db *sql.DB) error {
		var err error
		cfg, st, err = s.load(db)
		return err
	})
	return cfg, st, err
}

// LoadReadOnly reads the pool's files without opening or creating pool.lock.
func (s Store) LoadReadOnly() (Config, State, error) {
	if _, err := os.Stat(s.Root); errors.Is(err, fs.ErrNotExist) {
		return Config{}, State{}, nil
	}
	db, err := s.openDB(true)
	if err != nil && !os.IsNotExist(err) {
		return Config{}, State{}, err
	}
	if db != nil {
		defer db.Close()
	}
	return s.load(db)
}

func (s Store) load(db *sql.DB) (Config, State, error) {
	var cfg Config
	var st State
	if err := readJSON(s.Path("pool.json"), &cfg); err != nil {
		return cfg, st, err
	}
	// Translate old reserves before exposing the configuration to routing or
	// the page. Read-only commands leave the files alone. The next update
	// persists only the resulting stops, even if no other setting changes.
	for _, a := range cfg.Accounts {
		t := a.Thresholds
		if t == nil || t.Reserve5h == nil && t.ReserveWeekly == nil {
			continue
		}
		limits := ResolveThresholds(s.Spec, a)
		fold := func(stop int, reserve *int) *int {
			v := min(stop, 100-min(100, max(0, *reserve)))
			return &v
		}
		if t.Reserve5h != nil {
			t.Stop5h = fold(limits.Stop5h, t.Reserve5h)
			t.Reserve5h = nil
		}
		if t.ReserveWeekly != nil {
			t.StopWeekly = fold(limits.StopWeekly, t.ReserveWeekly)
			t.ReserveWeekly = nil
		}
		cfg.migratedLimits = true
	}
	var quota quotaFile
	if db == nil {
		if err := readJSON(s.Path("quota.json"), &quota); err != nil {
			return cfg, st, err
		}
	} else {
		var data []byte
		if err := db.QueryRow("SELECT data FROM current WHERE id=1").Scan(&data); err != nil {
			return cfg, st, err
		}
		if err := json.Unmarshal(data, &quota); err != nil {
			return cfg, st, err
		}
	}
	// An interrupted write can leave a zero-byte routing file. Once SQLite
	// supplies the readings, rebuild that transient state on the next update.
	// Keep migration, configuration and even partially written JSON strict.
	if err := readJSON(s.Path("state.json"), &st); err != nil && (db == nil || !errors.Is(err, errEmptyJSON)) {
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
	AskedAt          time.Time             `json:"asked_at,omitzero"`
	ProbedAt         time.Time             `json:"probed_at,omitzero"`
	Probing          time.Time             `json:"probing,omitzero"`
	ProbingOwner     string                `json:"probing_owner,omitempty"`
	UsageRetryAt     time.Time             `json:"usage_retry_at,omitzero"`
	UsageRetryStreak int                   `json:"usage_retry_streak,omitempty"`
	Banked           int                   `json:"banked_resets,omitempty"`
	ResetOptions     *ResetOptions         `json:"reset_options,omitempty"`
	Groups           map[string]quotaGroup `json:"groups,omitempty"`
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
			AskedAt:          account.QuotaAskedAt,
			ProbedAt:         account.QuotaProbedAt,
			Probing:          account.QuotaProbing,
			ProbingOwner:     account.QuotaProbingOwner,
			UsageRetryAt:     account.UsageRetryAt,
			UsageRetryStreak: account.UsageRetryStreak,
			Banked:           account.BankedResets,
			ResetOptions:     account.ResetOptions.Clone(),
			Groups:           map[string]quotaGroup{},
		}
		for group, state := range account.Groups {
			if state.Quota != nil || !state.NewestRead.IsZero() {
				q.Groups[group] = quotaGroup{Quota: state.Quota, NewestRead: state.NewestRead}
			}
		}
		if len(q.Groups) == 0 {
			q.Groups = nil
		}
		if q.AskedAt.IsZero() && q.ProbedAt.IsZero() && q.Probing.IsZero() && q.ProbingOwner == "" && q.UsageRetryAt.IsZero() && q.UsageRetryStreak == 0 && q.Banked == 0 && q.ResetOptions == nil && q.Groups == nil {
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
		if quota.Probing.After(account.QuotaProbing) || (quota.Probing.Equal(account.QuotaProbing) && quota.ProbingOwner != "") {
			account.QuotaProbing = quota.Probing
			account.QuotaProbingOwner = quota.ProbingOwner
		}
		account.UsageRetryAt = later(account.UsageRetryAt, quota.UsageRetryAt)
		if quota.UsageRetryStreak > account.UsageRetryStreak {
			account.UsageRetryStreak = quota.UsageRetryStreak
		}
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

var errEmptyJSON = errors.New("empty JSON file")

func readJSON(path string, into any) error {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if len(data) == 0 {
		return fmt.Errorf("read %s: %w", path, errEmptyJSON)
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
	var notify func()
	err := s.Wait.Lock(s.Path("pool.lock"), func() error {
		db, err := s.openDB(false)
		if err != nil {
			return err
		}
		defer db.Close()
		cfg, st, err := s.load(db)
		if err != nil {
			return err
		}
		before, _ := json.Marshal(cfg)
		beforeState, _ := json.Marshal(jobState(st))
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
		var prior []Event
		if len(events) > 0 {
			prior, err = records[Event](db, "SELECT data FROM events ORDER BY id")
			if err != nil {
				return err
			}
		}
		quota, err := json.Marshal(quotaOf(st))
		if err != nil {
			return err
		}
		if bytes.Equal(beforeQuota, quota) {
			quota = nil
		}
		if err = save(db, now, quota, history, events); err != nil {
			return err
		}
		if after, _ := json.Marshal(jobState(st)); !bytes.Equal(beforeState, after) {
			if err := writeJSON(s.Path("state.json"), jobState(st)); err != nil {
				return err
			}
		}
		if after, _ := json.Marshal(cfg); cfg.migratedLimits || !bytes.Equal(before, after) {
			if err := writeJSON(s.Path("pool.json"), cfg); err != nil {
				return err
			}
		}
		notify = func() { Notify(s.Spec, cfg, prior, events) }
		return nil
	})
	// A notification starts a process: never while others wait on the pool.
	if notify != nil {
		notify()
	}
	return err
}

func writeJSON(path string, value any) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	return jobs.WritePrivateFile(path, append(data, '\n'))
}

// Keep transient job state compatible with older workers without duplicating
// readings. Clone before stripping fields belonging to the database.
func jobState(st State) State {
	st = st.Clone()
	for name, a := range st.Accounts {
		a.QuotaAskedAt, a.QuotaProbedAt, a.QuotaProbing, a.QuotaProbingOwner = time.Time{}, time.Time{}, time.Time{}, ""
		a.UsageRetryAt, a.UsageRetryStreak = time.Time{}, 0
		a.BankedResets, a.ResetOptions = 0, nil
		for k, g := range a.Groups {
			g.Quota, g.NewestRead = nil, time.Time{}
			a.Groups[k] = g
		}
		st.Accounts[name] = a
	}
	return st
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
					if opts := cfg.Accounts[i].Claude; opts != nil {
						opts.Canceled = false
					}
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

// SetThresholds updates an account's per-window usage limits
// (0-100%) in pool.json. Unspecified (nil) fields retain their existing values.
func (s Store) SetThresholds(name string, patch Thresholds) (string, error) {
	for _, pair := range []struct {
		label string
		val   *int
	}{
		{"stop_5h", patch.Stop5h},
		{"stop_weekly", patch.StopWeekly},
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
				if patch.StopWeekly != nil {
					v := *patch.StopWeekly
					cur.StopWeekly = &v
				}
				cfg.Accounts[i].Thresholds = cur
				resolved = ResolveThresholds(s.Spec, cfg.Accounts[i])
				said := fmt.Sprintf("%s limits changed to %d%% for five hours and %d%% weekly",
					name, resolved.Stop5h, resolved.StopWeekly)
				return []Event{{At: now, Kind: EventThresholds, Account: name, Text: said}}, nil
			}
		}
		return nil, fmt.Errorf("the account pool has no account named %s", name)
	})
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("Updated %s limits (%d%% for five hours, %d%% weekly)",
		name, resolved.Stop5h, resolved.StopWeekly), nil
}

// Remove takes the account out of the pool, refusing while a job runs on it,
// and deletes its pool-managed folder (never deleting an external Home folder).
// Returns externalHome=true when the account pointed to an external folder that
// was left untouched.
func (s Store) Remove(name string) (externalHome bool, err error) {
	now := s.now()
	scan := s.Spec.scanRunning()
	err = s.Update(now, func(cfg *Config, st *State) ([]Event, error) {
		acc, ok := cfg.Find(name)
		if !ok {
			return nil, fmt.Errorf("the account pool has no account named %s", name)
		}
		externalHome = acc.Home != ""
		if scan.Err != nil {
			return nil, scan.Err
		}
		if scan.Missed(*st, name) {
			return nil, fmt.Errorf("a job just started on %s; wait for it or cancel it first", name)
		}
		if jobs := scan.Running[name]; len(jobs) > 0 {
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

// ReleaseReservation clears a reservation iff res still matches the stored
// lease, so an expired owner never clears a newer caller's reservation.
func (s Store) ReleaseReservation(res Reservation) error {
	if res.IsZero() {
		return nil
	}
	return s.Update(s.now(), func(cfg *Config, st *State) ([]Event, error) {
		account := st.Account(res.Account)
		if !account.OwnsProbe(res) {
			return nil, nil
		}
		*st = st.Clone()
		account = st.Account(res.Account)
		account.QuotaProbing, account.QuotaProbingOwner = time.Time{}, ""
		st.Accounts[res.Account] = account
		return nil, nil
	})
}

// RenewReservation extends an active reservation iff res still owns it.
func (s Store) RenewReservation(res Reservation, lease time.Duration) (Reservation, bool, error) {
	if res.IsZero() {
		return res, false, nil
	}
	var updated Reservation
	var ok bool
	now := s.now()
	err := s.Update(now, func(cfg *Config, st *State) ([]Event, error) {
		account := st.Account(res.Account)
		if !account.OwnsProbe(res) {
			return nil, nil
		}
		*st = st.Clone()
		account = st.Account(res.Account)
		account.QuotaProbing = now.Add(lease).UTC()
		st.Accounts[res.Account] = account
		updated = Reservation{Account: res.Account, Until: account.QuotaProbing, Owner: res.Owner}
		ok = true
		return nil, nil
	})
	return updated, ok, err
}

// StartReservationHeartbeat renews res periodically while a long operation
// (such as interactive sign-in) is running. Call stop before final state
// updates or release; current returns the latest renewed Reservation.
func (s Store) StartReservationHeartbeat(initial Reservation, lease time.Duration) (stop func(), current func() Reservation) {
	done := make(chan struct{})
	stopped := make(chan struct{})
	cur := initial
	mu := make(chan struct{}, 1)
	mu <- struct{}{}
	interval := max(lease/3, time.Second)
	go func() {
		defer close(stopped)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				<-mu
				res := cur
				mu <- struct{}{}
				updated, ok, err := s.RenewReservation(res, lease)
				if err == nil && ok {
					<-mu
					cur = updated
					mu <- struct{}{}
				}
			}
		}
	}()
	closed := false
	stop = func() {
		if !closed {
			closed = true
			close(done)
			<-stopped
		}
	}
	current = func() Reservation {
		<-mu
		res := cur
		mu <- struct{}{}
		return res
	}
	return stop, current
}
