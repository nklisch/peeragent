// Package codexpool is the pool of OpenAI Codex accounts Codex jobs run on.
// It shares the core pool logic in internal/accountpool (selection, quota
// tracking, per-account stop/reserve thresholds, weekly staggering and priming,
// persistence under one lock, notifications, and hand-on) and adds Codex's
// CODEX_HOME isolation, automatic adoption of the user's existing sign-in,
// `codex login` sign-in, and `codex app-server` usage and reset-credit client.
package codexpool

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/nklisch/peeragent/internal/accountpool"
	"github.com/nklisch/peeragent/internal/jobs"
)

// RootEnv overrides where the Codex account pool lives.
const RootEnv = "PEERAGENT_CODEX_POOL_DIR"

// QuotaGroupCodex is the single quota group for Codex models.
const QuotaGroupCodex = "codex"

// DefaultAccountName is the pool name given when adopting the existing single
// Codex sign-in (~/.codex or $CODEX_HOME).
const DefaultAccountName = "default"

// Groups are the Codex quota groups in display order.
var Groups = []string{QuotaGroupCodex}

// GroupModels lists the Codex models peeragent runs.
var GroupModels = map[string][]string{
	QuotaGroupCodex: {"gpt-6-luna", "gpt-6.1-terra", "gpt-6.2-sol", "gpt-6.3-astra"},
}

// GroupLabel is a quota group's human-readable label.
func GroupLabel(group string) string {
	return "Codex models"
}

func groupShort(group string) string {
	return "Codex"
}

// GroupForModel returns the quota group for any Codex model.
func GroupForModel(string) string { return QuotaGroupCodex }

// PrimeModel returns the lightweight Codex model used when priming a weekly slot.
func PrimeModel(string) string { return "luna" }

// QuotaReadable reports that Codex usage can be read on every platform via
// `codex app-server --listen stdio://`.
func QuotaReadable() bool { return true }

// Type aliases to the shared accountpool core.
type (
	Account            = accountpool.Account
	Config             = accountpool.Config
	State              = accountpool.State
	AccountState       = accountpool.AccountState
	GroupState         = accountpool.GroupState
	Reset              = accountpool.Reset
	Event              = accountpool.Event
	Quota              = accountpool.Quota
	Window             = accountpool.Window
	GroupQuota         = accountpool.GroupQuota
	Readings           = accountpool.Readings
	ResetOptions       = accountpool.ResetOptions
	ResetCredit        = accountpool.ResetCredit
	CreditsInfo        = accountpool.CreditsInfo
	Thresholds         = accountpool.Thresholds
	ResolvedThresholds = accountpool.ResolvedThresholds
	QuotaHistoryEntry  = accountpool.QuotaHistoryEntry
	SlotPlan           = accountpool.SlotPlan
	AccountSlot        = accountpool.AccountSlot
	PrimeRecord        = accountpool.PrimeRecord
	RunningJob         = accountpool.RunningJob
	Status             = accountpool.Status
	GroupStatus        = accountpool.GroupStatus
	NextPrimeStatus    = accountpool.NextPrimeStatus
	AccountStatus      = accountpool.AccountStatus
	AccountGroupStatus = accountpool.AccountGroupStatus
	PrimeStatus        = accountpool.PrimeStatus
	QuotaView          = accountpool.QuotaView
	Request            = accountpool.Request
	Decision           = accountpool.Decision
	Outcome            = accountpool.Outcome
	Refusal            = accountpool.Refusal
)

// Re-exported constants from accountpool.
const (
	QuotaFromJob   = accountpool.QuotaFromJob
	QuotaFromProbe = accountpool.QuotaFromProbe
	NotStarted     = accountpool.NotStarted
	WeekLength     = accountpool.WeekLength
	PrimePrompt    = accountpool.PrimePrompt

	ReasonActive  = accountpool.ReasonActive
	ReasonNext    = accountpool.ReasonNext
	ReasonResumed = accountpool.ReasonResumed
	ReasonPinned  = accountpool.ReasonPinned

	EventAdded        = accountpool.EventAdded
	EventSignedIn     = accountpool.EventSignedIn
	EventTested       = accountpool.EventTested
	EventNeedsSignIn  = accountpool.EventNeedsSignIn
	EventHeld         = accountpool.EventHeld
	EventCooling      = accountpool.EventCooling
	EventActive       = accountpool.EventActive
	EventHandedOff    = accountpool.EventHandedOff
	EventPoolSpent    = accountpool.EventPoolSpent
	EventEnabled      = accountpool.EventEnabled
	EventDisabled     = accountpool.EventDisabled
	EventPriority     = accountpool.EventPriority
	EventRemoved      = accountpool.EventRemoved
	EventSignInFailed = accountpool.EventSignInFailed
	EventPrimed       = accountpool.EventPrimed
	EventPrimeFailed  = accountpool.EventPrimeFailed
	EventReset        = accountpool.EventReset
	EventThresholds   = accountpool.EventThresholds
)

// Notifier shows one desktop notification. Tests replace it.
var Notifier = accountpool.Notifier

var quotaLimits = accountpool.DefaultQuotaLimits()
var primeLimits = accountpool.DefaultPrimeLimits()

// Spec is the Codex pool's provider specification.
var Spec = &accountpool.Spec{
	Provider:        "codex",
	SoftSlots:       true,
	DisplayName:     "Codex",
	CommandName:     "codex-pool",
	Agent:           "codex",
	RootEnv:         RootEnv,
	DefaultSubdir:   "codex-pool",
	Groups:          Groups,
	GroupForModel:   GroupForModel,
	GroupLabel:      GroupLabel,
	GroupShort:      groupShort,
	GroupModels:     GroupModels,
	PrimeModel:      PrimeModel,
	QuotaReadable:   QuotaReadable,
	QuotaSourceName: "codex",
	RunningJobs:     func() (map[string][]RunningJob, error) { return runningJobs() },
	QuotaLimits:     &quotaLimits,
	PrimeLimits:     &primeLimits,
	Notify: func(title, body string) {
		if Notifier != nil {
			Notifier(title, body)
		}
	},
	RemoveDir: removeAccountDir,
}

// Store keeps the Codex account pool's files under Root.
type Store struct {
	Root string
	// Wait is how long this store's callers wait for a busy pool.
	Wait accountpool.LockWait
}

func (s Store) base() accountpool.Store {
	return accountpool.Store{Root: s.Root, Spec: Spec, Wait: s.Wait}
}

// DefaultRoot is <user config dir>/peeragent/codex-pool, or RootEnv.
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

// ValidName reports whether name can name an account.
func ValidName(name string) bool { return accountpool.ValidName(name) }

// NameFor names a new account in the pool.
func NameFor(cfg Config, email string) (string, bool) { return accountpool.NameFor(cfg, email) }

// WindowName is a window's length for people: Weekly, 5-hour, Daily.
func WindowName(window string) string { return accountpool.WindowName(window) }

// Choose picks the account for an attempt on req.Model.
func Choose(cfg Config, st State, req Request, now time.Time) Decision {
	return accountpool.Choose(Spec, cfg, st, req, now)
}

// Take applies a decision to st.
func Take(st State, model string, decision Decision, job string, now time.Time) (State, []Event) {
	return accountpool.Take(Spec, st, model, decision, job, now)
}

// Observe records how an attempt on account ended.
func Observe(st State, name, model string, outcome Outcome, job string, now time.Time) (State, []Event) {
	return accountpool.Observe(Spec, st, name, model, outcome, job, now)
}

// SignedIn clears sign-in blocks on account name.
func SignedIn(st State, name string) State { return accountpool.SignedIn(st, name) }

// ApplyQuota keeps a reading of account name.
func ApplyQuota(st State, name string, readings Readings, source string, now time.Time) State {
	return accountpool.ApplyQuota(Spec, st, name, readings, source, now)
}

// PlanGroup computes the staggered weekly slot plan for group.
func PlanGroup(cfg Config, st State, group string, now time.Time) SlotPlan {
	return accountpool.PlanGroup(Spec, cfg, st, group, now)
}

// PlanGroupMinHold computes the hold-minimising slot plan for comparison.
func PlanGroupMinHold(cfg Config, st State, group string, now time.Time) SlotPlan {
	return accountpool.PlanGroupMinHold(Spec, cfg, st, group, now)
}

// View builds the pool status at now.
func View(cfg Config, st State, running map[string][]RunningJob, now time.Time) Status {
	return accountpool.View(Spec, cfg, st, running, now)
}

// RunningJobs reads the job index for running Codex jobs that name a pool
// account and whose worker is alive.
func RunningJobs() (map[string][]RunningJob, error) {
	return accountpool.RunningJobsForAgent("codex", GroupForModel)
}

// AccountDir returns the CODEX_HOME directory for name (its external Home if
// adopted, else <Root>/accounts/<name>).
func (s Store) AccountDir(name string) string {
	cfg, _, err := s.LoadReadOnly()
	if err == nil {
		return s.base().AccountDirFor(cfg, name)
	}
	return s.base().ManagedAccountDir(name)
}

// ManagedAccountDir returns the pool-managed folder path for name.
func (s Store) ManagedAccountDir(name string) string { return s.base().ManagedAccountDir(name) }

// Load reads one consistent view of the pool.
func (s Store) Load() (Config, State, error) { return s.base().Load() }

// LoadReadOnly reads pool files without creating pool.lock.
func (s Store) LoadReadOnly() (Config, State, error) { return s.base().LoadReadOnly() }

// Configured reports whether the pool has any account.
func (s Store) Configured() (bool, error) { return s.base().Configured() }

// Update changes the pool under pool.lock.
func (s Store) Update(now time.Time, fn func(cfg *Config, st *State) ([]Event, error)) error {
	return s.base().Update(now, fn)
}

// Events returns recent events, oldest first.
func (s Store) Events() ([]Event, error) { return s.base().Events() }

// QuotaHistory returns recorded quota readings, oldest first.
func (s Store) QuotaHistory() ([]QuotaHistoryEntry, error) { return s.base().QuotaHistory() }

// PrimeNext runs due weekly priming for group.
func (s Store) PrimeNext(
	ctx context.Context,
	group string,
	nowFn func() time.Time,
	probeFn func(ctx context.Context, account string, groups []string) (bool, error),
	runFn func(ctx context.Context, account, group string) error,
) (account string, ran bool, err error) {
	return s.base().PrimeNext(ctx, group, nowFn, probeFn, runFn)
}

// RunPrimeJob runs one priming job as an ordinary pinned peeragent CLI job.
func (s Store) RunPrimeJob(ctx context.Context, exe, account, group string) error {
	return s.base().RunPrimeJob(ctx, exe, account, group)
}

// DefaultCodexHome returns the user's default Codex home ($CODEX_HOME if set,
// else ~/.codex).
func DefaultCodexHome() string {
	if env := strings.TrimSpace(os.Getenv("CODEX_HOME")); env != "" {
		if abs, err := filepath.Abs(env); err == nil {
			return abs
		}
		return env
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".codex")
}

// EnsureAdopted adopts the user's existing single Codex sign-in (~/.codex or
// $CODEX_HOME) as the pool's first account ("default", priority 0) when the
// pool has not been initialized yet (no pool.json exists). The adopted account
// points directly at that existing CODEX_HOME so no history or credentials are
// copied and active Codex sessions continue undisturbed. Once pool.json exists,
// EnsureAdopted is a no-op, so removing the adopted account will not re-add it.
func (s Store) EnsureAdopted() (bool, error) {
	poolPath := s.base().Path("pool.json")
	if _, err := os.Stat(poolPath); err == nil {
		return false, nil
	}
	defaultHome := DefaultCodexHome()
	if defaultHome == "" {
		return false, nil
	}
	if rootAbs, err := filepath.Abs(s.Root); err == nil {
		if rel, err := filepath.Rel(rootAbs, defaultHome); err == nil && !strings.HasPrefix(rel, "..") {
			return false, nil
		}
	}
	if !hasExistingSignIn(defaultHome) {
		return false, nil
	}
	adopted := false
	now := s.now()
	err := s.Update(now, func(cfg *Config, _ *State) ([]Event, error) {
		if _, err := os.Stat(poolPath); err == nil {
			return nil, nil
		}
		if len(cfg.Accounts) > 0 {
			return nil, nil
		}
		cfg.Accounts = append(cfg.Accounts, Account{
			Name:      DefaultAccountName,
			Priority:  0,
			Enabled:   true,
			Automatic: true,
			Home:      defaultHome,
		})
		adopted = true
		return []Event{{At: now, Kind: EventAdded, Account: DefaultAccountName, Text: "adopted existing Codex sign-in"}}, nil
	})
	return adopted, err
}

// hasExistingSignIn reports whether codexHome holds an existing Codex sign-in
// without opening, reading, or printing any credential file.
func hasExistingSignIn(codexHome string) bool {
	if info, err := os.Stat(filepath.Join(codexHome, "auth.json")); err == nil && !info.IsDir() && info.Size() > 0 {
		return true
	}
	// On macOS/Windows Codex may store credentials in the OS keyring rather
	// than auth.json. Only probe `codex login status` if the directory itself
	// already exists.
	if info, err := os.Stat(codexHome); err != nil || !info.IsDir() {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	return checkLoginStatus(ctx, codexHome) == nil
}

// AdoptedAccountName returns the name of the pool account pointing at
// DefaultCodexHome(), if any.
func (s Store) AdoptedAccountName(cfg Config) string {
	home := DefaultCodexHome()
	if home == "" {
		return ""
	}
	for _, acc := range cfg.Accounts {
		if acc.Home != "" && filepath.Clean(acc.Home) == filepath.Clean(home) {
			return acc.Name
		}
	}
	return ""
}

// Prepare makes a pool-managed account's folder ready for codex.
func (s Store) Prepare(name string) error {
	if !ValidName(name) {
		return fmt.Errorf("account name %q: use letters, digits and . _ @ + -, starting with a letter or digit", name)
	}
	cfg, _, err := s.LoadReadOnly()
	if err == nil {
		if acc, ok := cfg.Find(name); ok && acc.Home != "" {
			// External adopted home: never overwrite or re-prepare its files.
			return nil
		}
	}
	return s.prepareDir(s.ManagedAccountDir(name))
}

// PrepareNew allocates a staging directory for a new account before sign-in.
func (s Store) PrepareNew() (string, error) {
	return s.base().PrepareNewDir(s.prepareDir)
}

// Adopt renames a staging directory to accounts/<name>.
func (s Store) Adopt(dir, name string) error { return s.base().Adopt(dir, name) }

// Discard removes an unused staging directory.
func (s Store) Discard(dir string) error { return s.base().Discard(dir) }

// sharedUserFolders are read-mostly config directories from ~/.codex linked
// into pool-managed account homes so every Codex account sees the designer's
// skills, rules, and plugins without sharing auth.json or session databases.
var sharedUserFolders = []string{"skills", "rules", "plugins"}

func (s Store) prepareDir(dir string) error {
	for _, folder := range []string{s.Root, filepath.Dir(dir), dir} {
		if err := os.MkdirAll(folder, 0o700); err != nil {
			return err
		}
		if runtime.GOOS != "windows" {
			if err := os.Chmod(folder, 0o700); err != nil {
				return err
			}
		}
	}
	seedUserConfig(dir)
	return nil
}

// seedUserConfig copies ~/.codex/config.toml (once, if absent) and links
// skills/rules/plugins into dir. It never copies or reads auth.json.
func seedUserConfig(dir string) {
	source := DefaultCodexHome()
	if source == "" || filepath.Clean(source) == filepath.Clean(dir) {
		return
	}
	// Copy config.toml if absent so trusted projects, profiles, and MCP config
	// carry over without concurrent-write conflicts across accounts.
	dstConfig := filepath.Join(dir, "config.toml")
	if _, err := os.Stat(dstConfig); errors.Is(err, fs.ErrNotExist) {
		if data, err := os.ReadFile(filepath.Join(source, "config.toml")); err == nil && len(data) > 0 {
			_ = jobs.AtomicWriteFile(dstConfig, data, 0o600)
		}
	}
	for _, name := range sharedUserFolders {
		target := filepath.Join(source, name)
		if info, err := os.Stat(target); err != nil || !info.IsDir() {
			continue
		}
		link := filepath.Join(dir, name)
		if _, err := os.Lstat(link); err == nil {
			continue
		}
		if err := os.Symlink(target, link); err != nil && runtime.GOOS == "windows" {
			_, _ = exec.Command("cmd", "/c", "mklink", "/J", link, target).CombinedOutput()
		}
	}
}

func removeAccountDir(dir string) error {
	for _, name := range sharedUserFolders {
		link := filepath.Join(dir, name)
		if info, err := os.Lstat(link); err == nil && info.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
			if err := os.Remove(link); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return fmt.Errorf("remove %s link in %s: %w", name, dir, err)
			}
		}
	}
	return os.RemoveAll(dir)
}

func (s Store) now() time.Time { return time.Now().UTC() }

// Ensure unused imports never creep in.
var _ = bytes.TrimSpace

func (s Store) RecentHistory(name string) ([]QuotaHistoryEntry, error) {
	return s.base().RecentHistory(name)
}

func (s Store) RecentEvents(n int) ([]Event, error) { return s.base().RecentEvents(n) }
