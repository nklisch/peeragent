// Package agypool is the pool of Google Antigravity accounts Gemini jobs run
// on. Its core (this file, choose.go, observe.go, view.go) is pure: the clock
// is passed in and nothing reads or writes files. The store beside it keeps
// the pool's files under one lock, and the job port lets the Gemini runner
// ask for accounts and report how each attempt ended.
//
// Each quota group (every Gemini model; every non-Google model) has one active
// account that every job of the group takes while it has room, so the
// provider's prompt cache stays warm. When it stops being a candidate the
// group moves to the account whose known reset is soonest. What the pool knows
// about quota it learns from its own jobs' stops and from agy itself: each
// agy the pool starts reports every model's quota left (quota.go).
package agypool

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/nklisch/peeragent/internal/gemini"
)

// Groups are the quota groups an account has, in display order.
var Groups = []string{gemini.QuotaGroupGemini, gemini.QuotaGroupNonGoogle}

// GroupModels names the models peeragent runs in each quota group.
var GroupModels = map[string][]string{
	gemini.QuotaGroupGemini:    {"gemini-4-neon", "gemini-4-carbon"},
	gemini.QuotaGroupNonGoogle: {"claude-opus-5-5"},
}

// GroupLabel is a quota group's name for people.
func GroupLabel(group string) string {
	if group == gemini.QuotaGroupNonGoogle {
		return "non-Google models (Opus)"
	}
	return "Gemini models (Neon, Carbon)"
}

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

// WithEmail is the account whose Google account is email, if any.
func (c Config) WithEmail(email string) (Account, bool) {
	email = strings.ToLower(strings.TrimSpace(email))
	for _, account := range c.Accounts {
		if email != "" && account.Email == email {
			return account, true
		}
	}
	return Account{}, false
}

// Account is one account in pool.json.
type Account struct {
	Name     string `json:"name"`
	Priority int    `json:"priority"`
	Enabled  bool   `json:"enabled"`
	// Automatic accounts are chosen for unpinned jobs; a manual one only by
	// --account.
	Automatic  bool   `json:"automatic"`
	T3Instance string `json:"t3_instance,omitempty"`
	// Email is the Google account agy said it signed in as. It stays in the
	// pool's own files (0600): job results name the account, never this.
	Email string `json:"email,omitempty"`
}

// Config is pool.json: the accounts the designer set up.
type Config struct {
	Accounts []Account `json:"accounts"`
	// NotificationsOff stops the desktop notifications.
	NotificationsOff bool `json:"notifications_off,omitempty"`
}

func (c Config) find(name string) (Account, bool) {
	for _, account := range c.Accounts {
		if account.Name == name {
			return account, true
		}
	}
	return Account{}, false
}

// Has reports whether the pool has an account named name.
func (c Config) Has(name string) bool {
	_, ok := c.find(name)
	return ok
}

// State is state.json: what the pool has learned from its jobs.
type State struct {
	Accounts map[string]AccountState `json:"accounts,omitempty"`
	// Active names each quota group's active account.
	Active map[string]string `json:"active,omitempty"`
}

// AccountState is what is known of one account. Every time in it is an
// instant compared with now: a hold or a cooldown past its time is none.
type AccountState struct {
	NeedsSignIn       time.Time     `json:"needs_sign_in,omitzero"`
	NeedsVerification *Verification `json:"needs_verification,omitempty"`
	CooldownUntil     time.Time     `json:"cooldown_until,omitzero"`
	CooldownReason    string        `json:"cooldown_reason,omitempty"`
	Streak            int           `json:"streak,omitempty"`
	LastUsedAt        time.Time     `json:"last_used_at,omitzero"`
	// QuotaAskedAt is when a job's agy was last asked for the quota, and
	// QuotaProbedAt when an agy was last started only to ask.
	QuotaAskedAt  time.Time `json:"quota_asked_at,omitzero"`
	QuotaProbedAt time.Time `json:"quota_probed_at,omitzero"`
	// QuotaProbing is when the probe in flight ends at the latest: until then
	// no job takes the account, so a probe's agy and a job's never meet.
	QuotaProbing time.Time `json:"quota_probing,omitzero"`
	// BankedResets is how many banked resets agy last said the account could
	// claim in the desktop app. The pool never claims one.
	BankedResets int `json:"banked_resets,omitempty"`
	// Groups holds each quota group's hold and the resets the account was
	// told for it.
	Groups map[string]GroupState `json:"groups,omitempty"`
}

// Verification is Google asking for the account to be verified.
type Verification struct {
	Since time.Time `json:"since"`
	URL   string    `json:"url,omitempty"`
}

// GroupState is one quota group on one account. Antigravity names no
// separate windows; each stop is a hold until a time, and the resets list
// keeps room for telling windows apart if it ever names them.
type GroupState struct {
	HeldUntil time.Time `json:"held_until,omitzero"`
	// Stop is the stop's own words and Model the model it stopped.
	Stop   string  `json:"stop,omitempty"`
	Model  string  `json:"model,omitempty"`
	Resets []Reset `json:"resets,omitempty"`
	// Quota is agy's latest reading of the group, and NewestRead when the
	// newest reading it has seen was taken; it outlives the reading (Tidy).
	// Prime lives in prime.json so older binaries rewriting state.json or
	// quota.json cannot drop it.
	Quota      *Quota       `json:"quota,omitempty"`
	NewestRead time.Time    `json:"newest_read,omitzero"`
	Prime      *PrimeRecord `json:"-"`
}

// Reset is a quota reset a stop named, and when the stop was seen.
type Reset struct {
	At   time.Time `json:"at"`
	Told time.Time `json:"told"`
}

func (s State) clone() State {
	out := State{Accounts: map[string]AccountState{}, Active: maps.Clone(s.Active)}
	if out.Active == nil {
		out.Active = map[string]string{}
	}
	for name, account := range s.Accounts {
		if account.NeedsVerification != nil {
			verification := *account.NeedsVerification
			account.NeedsVerification = &verification
		}
		groups := map[string]GroupState{}
		for group, state := range account.Groups {
			state.Resets = slices.Clone(state.Resets)
			if state.Quota != nil {
				quota := *state.Quota
				quota.Windows = slices.Clone(quota.Windows)
				state.Quota = &quota
			}
			state.Prime = state.Prime.clone()
			groups[group] = state
		}
		account.Groups = groups
		out.Accounts[name] = account
	}
	return out
}

func (s State) account(name string) AccountState {
	account := s.Accounts[name]
	if account.Groups == nil {
		account.Groups = map[string]GroupState{}
	}
	return account
}

// signInBlocked says the account cannot run until it is signed in or
// verified again.
func (a AccountState) signInBlocked() bool {
	return !a.NeedsSignIn.IsZero() || a.NeedsVerification != nil
}

func (a AccountState) cooling(now time.Time) bool { return now.Before(a.CooldownUntil) }

// held says a stop or an empty fresh reading holds the group.
func (a AccountState) held(group string, now time.Time) bool {
	return !a.holdUntil(group, now).IsZero()
}

// Tidy drops what has lapsed: holds and cooldowns past their time, and
// accounts and active pointers the pool no longer has.
func Tidy(cfg Config, st State, now time.Time) State {
	st = st.clone()
	for name, account := range st.Accounts {
		if !cfg.Has(name) {
			delete(st.Accounts, name)
			continue
		}
		if !now.Before(account.CooldownUntil) {
			account.CooldownUntil, account.CooldownReason = time.Time{}, ""
		}
		if !now.Before(account.QuotaProbing) {
			account.QuotaProbing = time.Time{}
		}
		for group, state := range account.Groups {
			if !now.Before(state.HeldUntil) {
				state.HeldUntil, state.Stop, state.Model = time.Time{}, "", ""
			}
			if state.Quota != nil && len(state.Quota.live(now)) == 0 {
				// The window it read has reset: it says nothing now.
				state.Quota = nil
			}
			if now.Sub(state.NewestRead) > quotaLimits.newestKept {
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
				if state.Prime.empty() {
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
