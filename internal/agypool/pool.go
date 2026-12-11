// Package agypool is the pool of Google Antigravity accounts Gemini jobs run
// on. It builds on internal/accountpool for the shared pool store, selection,
// staggering, priming, and status logic, adding Antigravity's loopback quota
// reader, OAuth code-paste sign-in, and conversation token-spend reader.
package agypool

import (
	"time"

	"github.com/nklisch/peeragent/internal/accountpool"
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

func groupShort(group string) string {
	if group == gemini.QuotaGroupNonGoogle {
		return "Claude/GPT"
	}
	return "Gemini"
}

// Type aliases to the shared accountpool core so agypool and codexpool share
// one implementation and wire schema.
type (
	Account            = accountpool.Account
	Config             = accountpool.Config
	State              = accountpool.State
	AccountState       = accountpool.AccountState
	Verification       = accountpool.Verification
	GroupState         = accountpool.GroupState
	Reset              = accountpool.Reset
	Event              = accountpool.Event
	Quota              = accountpool.Quota
	Window             = accountpool.Window
	GroupQuota         = accountpool.GroupQuota
	Readings           = accountpool.Readings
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
	Thresholds         = accountpool.Thresholds
	ResolvedThresholds = accountpool.ResolvedThresholds
	Request            = accountpool.Request
)

// Spec is the Antigravity pool's provider specification.
var Spec = &accountpool.Spec{
	Provider:            "agy",
	DisplayName:         "Antigravity",
	CommandName:         "agy-pool",
	Agent:               "gemini",
	RootEnv:             RootEnv,
	DefaultSubdir:       "agy-pool",
	Groups:              Groups,
	GroupForModel:       gemini.QuotaGroup,
	GroupLabel:          GroupLabel,
	GroupShort:          groupShort,
	GroupModels:         GroupModels,
	PrimeModel:          PrimeModel,
	QuotaReadable:       QuotaReadable,
	QuotaUnreadableNote: quotaUnreadable,
	QuotaSourceName:     "agy",
	RunningJobs:         func() (map[string][]RunningJob, error) { return runningJobs() },
	GetQuotaLimits:      func() accountpool.QuotaLimits { return currentQuotaLimits() },
	GetPrimeLimits:      func() accountpool.PrimeLimits { return currentPrimeLimits() },
	Notify:              func(title, body string) { if Notifier != nil { Notifier(title, body) } },
	RemoveDir:           removeAccountDir,
	HistoryMaxBytes:     &quotaHistoryMaxBytes,
}

// ValidName reports whether name can name an account.
func ValidName(name string) bool { return accountpool.ValidName(name) }

// NameFor names a new account in the pool.
func NameFor(cfg Config, email string) (string, bool) { return accountpool.NameFor(cfg, email) }

// Tidy drops lapsed holds, cooldowns, and removed accounts.
func Tidy(cfg Config, st State, now time.Time) State { return accountpool.Tidy(Spec, cfg, st, now) }
