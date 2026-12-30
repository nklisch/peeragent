package accountpool

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"
)

var accountName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._@+-]{0,127}$`)

// ValidName reports whether name can name an account: it is also the
// account's folder name, so an email address fits and a path does not.
func ValidName(name string) bool {
	return accountName.MatchString(name) && !strings.Contains(name, "..") && !strings.HasSuffix(name, ".")
}

// NameFor names a new account in the pool: the part of its email before the
// @ while no other account has that name or that part, else the whole
// address; with no email, or neither free, the first free account1,
// account2, ... fromEmail says the name came from the email.
func NameFor(cfg Config, email string) (name string, fromEmail bool) {
	email = strings.ToLower(strings.TrimSpace(email))
	if local, _, ok := strings.Cut(email, "@"); ok {
		clash := cfg.Has(local) || !ValidName(local)
		for _, account := range cfg.Accounts {
			if other, _, _ := strings.Cut(account.Email, "@"); other == local {
				clash = true
			}
		}
		if !clash {
			return local, true
		}
		if ValidName(email) && !cfg.Has(email) {
			return email, true
		}
	}
	for n := 1; ; n++ {
		if name := fmt.Sprintf("account%d", n); !cfg.Has(name) {
			return name, false
		}
	}
}

// WithEmail is the account whose provider account is email, if any.
func (c Config) WithEmail(email string) (Account, bool) {
	email = strings.ToLower(strings.TrimSpace(email))
	for _, account := range c.Accounts {
		if email != "" && account.Email == email {
			return account, true
		}
	}
	return Account{}, false
}

// Thresholds stores only the visible stops. Unset windows use the provider defaults.
type Thresholds struct {
	Reserve5h     *int `json:"reserve_5h,omitempty"` // Legacy input only.
	ReserveWeekly *int `json:"reserve_weekly,omitempty"`
	Stop5h        *int `json:"stop_5h,omitempty"`
	StopWeekly    *int `json:"stop_weekly,omitempty"`
}

// ResolvedThresholds are the effective 0-100% thresholds for an account.
type ResolvedThresholds struct {
	Stop5h     int `json:"stop_5h"`
	StopWeekly int `json:"stop_weekly"`
}

func ResolveThresholds(spec *Spec, account Account) ResolvedThresholds {
	defaults := spec.limits()
	t := account.Thresholds
	if t == nil {
		t = &Thresholds{}
	}
	limit := func(stop *int, low float64) int {
		if stop == nil {
			return int(100 - low*100 + .5)
		}
		return min(100, max(0, *stop))
	}
	return ResolvedThresholds{Stop5h: limit(t.Stop5h, defaults.Low), StopWeekly: limit(t.StopWeekly, defaults.LowWeekly)}
}

// ResetSchedule records consent for one specific credit, including its
// deadline even when a failed usage read leaves no current offers.
type ResetSchedule struct {
	At        time.Time `json:"at"`
	ExpiresAt time.Time `json:"expires_at"`
	RetryAt   time.Time `json:"retry_at,omitzero"`
	Failure   string    `json:"failure,omitempty"`
}

// Account is one account in pool.json.
type Account struct {
	ScheduledResets map[string]ResetSchedule `json:"scheduled_resets,omitempty"`
	PlannedResets   map[string]bool          `json:"planned_resets,omitempty"`
	Name            string                   `json:"name"`
	Priority        int                      `json:"priority"`
	Enabled         bool                     `json:"enabled"`
	// Automatic accounts are chosen for unpinned jobs; a manual one only by
	// --account.
	Automatic  bool   `json:"automatic"`
	T3Instance string `json:"t3_instance,omitempty"`
	// Email is the provider account signed in. It stays in the pool's own
	// files (0600): job results name the account by pool name, never this.
	Email string `json:"email,omitempty"`
	// Home is an external home directory (such as ~/.codex for an adopted
	// existing sign-in). Empty means the pool manages accounts/<name> itself.
	Home string `json:"home,omitempty"`
	// Thresholds holds per-window usage limits.
	Thresholds   *Thresholds    `json:"thresholds,omitempty"`
	WindowLimits map[string]int `json:"window_limits,omitempty"`
	Claude       *ClaudeOptions `json:"claude,omitempty"`
}

// ClaudeOptions keeps routing settings apart from the private CLI login.
// Source is a hash of the local profile ID, never an account identity.
type ClaudeOptions struct {
	Canceled  bool   `json:"canceled,omitempty"`
	Source    string `json:"source"`
	Subagents bool   `json:"subagents,omitempty"`
	SkipShort bool   `json:"skip_short,omitempty"`
}

// ClaudeSplit limits new automatic sessions to Across subscriptions among
// the first Top by priority. A zero Top considers every available account.
type ClaudeSplit struct {
	Enabled bool `json:"enabled"`
	Across  int  `json:"across"`
	Top     int  `json:"top"`
}

// ClaudeSession records routing only. Its key in State is a session ID digest.
type ClaudeSession struct {
	Account string    `json:"account"`
	Family  string    `json:"family"`
	Seen    time.Time `json:"seen"`
}

// Config is pool.json: the accounts the designer set up.
type Config struct {
	migratedLimits bool
	ClaudeSplit    ClaudeSplit `json:"claude_split,omitzero"`
	// ClaudeCompress lets the Claude gateway gzip large requests to Anthropic.
	ClaudeCompress bool      `json:"claude_compress,omitempty"`
	Accounts       []Account `json:"accounts"`
	// NotificationsOff stops the desktop notifications.
	NotificationsOff bool `json:"notifications_off,omitempty"`
}

// Find returns the account named name, if present.
func (c Config) Find(name string) (Account, bool) {
	for _, account := range c.Accounts {
		if account.Name == name {
			return account, true
		}
	}
	return Account{}, false
}

// Has reports whether the pool has an account named name.
func (c Config) Has(name string) bool {
	_, ok := c.Find(name)
	return ok
}

// State is state.json: what the pool has learned from its jobs.
type State struct {
	ClaudeSessions map[string]ClaudeSession `json:"claude_sessions,omitempty"`
	Accounts       map[string]AccountState  `json:"accounts,omitempty"`
	// Active names each quota group's active account.
	Active map[string]string `json:"active,omitempty"`
}

// AccountState is what is known of one account. Every time in it is an
// instant compared with now: a hold or a cooldown past its time is none.
type AccountState struct {
	UsageFailedAt     time.Time     `json:"usage_failed_at,omitzero"`
	NeedsSignIn       time.Time     `json:"needs_sign_in,omitzero"`
	NeedsVerification *Verification `json:"needs_verification,omitempty"`
	CooldownUntil     time.Time     `json:"cooldown_until,omitzero"`
	CooldownReason    string        `json:"cooldown_reason,omitempty"`
	Streak            int           `json:"streak,omitempty"`
	LastUsedAt        time.Time     `json:"last_used_at,omitzero"`
	// ServedAt records the last completed gateway turn for each model family.
	ServedAt map[string]time.Time `json:"served_at,omitempty"`
	// QuotaAskedAt is when a running job was last asked for quota, and
	// QuotaProbedAt when an idle probe last ran.
	QuotaAskedAt  time.Time `json:"quota_asked_at,omitzero"`
	QuotaProbedAt time.Time `json:"quota_probed_at,omitzero"`
	// QuotaProbing is when the probe in flight ends at the latest, and
	// QuotaProbingOwner identifies the reservation's holder so an expired
	// owner can never clear or overwrite a newer one.
	QuotaProbing      time.Time `json:"quota_probing,omitzero"`
	QuotaProbingOwner string    `json:"quota_probing_owner,omitempty"`
	// UsageRetryAt is when usage reads may try again after a provider wait
	// (HTTP 429 / busy). It throttles usage reads without cooling jobs.
	UsageRetryAt     time.Time `json:"usage_retry_at,omitzero"`
	UsageRetryStreak int       `json:"usage_retry_streak,omitempty"`
	// BankedResets is how many banked resets agy last said the account could
	// claim in the desktop app. The pool never claims one.
	BankedResets int `json:"banked_resets,omitempty"`
	// ResetOptions holds provider-reported usage reset and credit options
	// (e.g., Codex rate-limit reset credits and credit balance).
	ResetOptions *ResetOptions `json:"reset_options,omitempty"`
	// Groups holds each quota group's hold and the resets the account was
	// told for it.
	Groups map[string]GroupState `json:"groups,omitempty"`
}

// Verification is the provider asking for the account to be verified.
type Verification struct {
	Since time.Time `json:"since"`
	URL   string    `json:"url,omitempty"`
}

// GroupState is one quota group on one account.
type GroupState struct {
	HeldAt     time.Time    `json:"held_at,omitzero"`
	HeldUntil  time.Time    `json:"held_until,omitzero"`
	FreeSince  time.Time    `json:"free_since,omitzero"`
	FreeReads  int          `json:"free_reads,omitempty"`
	Stop       string       `json:"stop,omitempty"`
	Model      string       `json:"model,omitempty"`
	Resets     []Reset      `json:"resets,omitempty"`
	Quota      *Quota       `json:"quota,omitempty"`
	NewestRead time.Time    `json:"newest_read,omitzero"`
	Prime      *PrimeRecord `json:"-"`
}

// Reset is a quota reset a stop named, and when the stop was seen.
type Reset struct {
	At   time.Time `json:"at"`
	Told time.Time `json:"told"`
}

// Clone returns a deep copy of State.
func (s State) Clone() State {
	out := State{Accounts: map[string]AccountState{}, Active: maps.Clone(s.Active), ClaudeSessions: maps.Clone(s.ClaudeSessions)}
	if out.Active == nil {
		out.Active = map[string]string{}
	}
	for name, account := range s.Accounts {
		if account.NeedsVerification != nil {
			verification := *account.NeedsVerification
			account.NeedsVerification = &verification
		}
		account.ResetOptions = account.ResetOptions.Clone()
		account.ServedAt = maps.Clone(account.ServedAt)
		groups := map[string]GroupState{}
		for group, state := range account.Groups {
			state.Resets = slices.Clone(state.Resets)
			if state.Quota != nil {
				quota := *state.Quota
				quota.Windows = slices.Clone(quota.Windows)
				state.Quota = &quota
			}
			state.Prime = state.Prime.Clone()
			groups[group] = state
		}
		account.Groups = groups
		out.Accounts[name] = account
	}
	return out
}

// Account returns the state for name with an initialized Groups map.
func (s State) Account(name string) AccountState {
	account := s.Accounts[name]
	if account.Groups == nil {
		account.Groups = map[string]GroupState{}
	}
	return account
}

// SignInBlocked says the account cannot run until it is signed in or
// verified again.
func (a AccountState) SignInBlocked() bool {
	return !a.NeedsSignIn.IsZero() || a.NeedsVerification != nil
}

// Cooling reports whether the account is currently in a cooldown period.
func (a AccountState) Cooling(now time.Time) bool { return now.Before(a.CooldownUntil) }

// UsageWaiting reports whether usage reads must wait after a provider backoff.
func (a AccountState) UsageWaiting(now time.Time) bool { return now.Before(a.UsageRetryAt) }

// OwnsProbe reports whether res still names this account's live reservation.
func (a AccountState) OwnsProbe(res Reservation) bool {
	return !res.Until.IsZero() && a.QuotaProbing.Equal(res.Until) && a.QuotaProbingOwner == res.Owner
}

// Held says a stop or an empty fresh reading holds the group.
func (a AccountState) Held(spec *Spec, group string, now time.Time) bool {
	return !a.HoldUntil(spec, group, now).IsZero()
}

// HeldFor says a stop, an empty fresh reading, or (when applyLimits is true)
// a window at or above its configured usage limit holds the group.
func (a AccountState) HeldFor(spec *Spec, account Account, group string, now time.Time, applyLimits bool) bool {
	return !a.HoldUntilFor(spec, account, group, now, applyLimits).IsZero()
}

// Tidy drops what has lapsed: holds and cooldowns past their time, and
// accounts and active pointers the pool no longer has.
func Tidy(spec *Spec, cfg Config, st State, now time.Time) State {
	limits := spec.limits()
	st = st.Clone()
	for name, account := range st.Accounts {
		if !cfg.Has(name) {
			delete(st.Accounts, name)
			continue
		}
		if !now.Before(account.CooldownUntil) {
			account.CooldownUntil, account.CooldownReason = time.Time{}, ""
		}
		if !now.Before(account.QuotaProbing) {
			account.QuotaProbing, account.QuotaProbingOwner = time.Time{}, ""
		}
		if !now.Before(account.UsageRetryAt) {
			account.UsageRetryAt = time.Time{}
		}
		for group, state := range account.Groups {
			if !now.Before(state.HeldUntil) {
				state.HeldAt, state.HeldUntil = time.Time{}, time.Time{}
				state.FreeSince, state.FreeReads = time.Time{}, 0
				state.Stop, state.Model = "", ""
			}
			if state.Quota != nil && len(state.Quota.Live(now)) == 0 {
				state.Quota = nil
			}
			if now.Sub(state.NewestRead) > limits.NewestKept {
				state.NewestRead = time.Time{}
			}
			if state.Prime != nil {
				if !now.Before(state.Prime.InFlightUntil) {
					state.Prime.InFlightUntil = time.Time{}
				}
				if !state.Prime.PrimedAt.IsZero() && now.Sub(state.Prime.PrimedAt) >= WeekLength {
					state.Prime.PrimedAt = time.Time{}
				}
				if !state.Prime.FailedAt.IsZero() && now.Sub(state.Prime.FailedAt) >= WeekLength {
					state.Prime.FailedAt, state.Prime.Failures, state.Prime.Error = time.Time{}, 0, ""
				}
				if state.Prime.Empty() {
					state.Prime = nil
				}
			}
			if state.HeldUntil.IsZero() && len(state.Resets) == 0 && state.Quota == nil && state.NewestRead.IsZero() && state.Prime == nil {
				delete(account.Groups, group)
				continue
			}
			account.Groups[group] = state
		}
		st.Accounts[name] = account
	}
	for group, name := range st.Active {
		if !cfg.Has(name) {
			delete(st.Active, group)
		}
	}
	return st
}
