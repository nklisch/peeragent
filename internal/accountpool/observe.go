package accountpool

import (
	"slices"
	"time"
)

// Event records a pool change: what the pool did and why, for the page
// and for anyone reading the pool's history.
type Event struct {
	At      time.Time `json:"at"`
	Kind    string    `json:"kind"`
	Account string    `json:"account,omitempty"`
	From    string    `json:"from,omitempty"`
	Group   string    `json:"group,omitempty"`
	Model   string    `json:"model,omitempty"`
	Job     string    `json:"job,omitempty"`
	Until   time.Time `json:"until,omitzero"`
	Text    string    `json:"text,omitempty"`
}

// Event kinds.
const (
	EventAdded        = "added"
	EventSignedIn     = "signed_in"
	EventTested       = "tested"
	EventNeedsSignIn  = "needs_sign_in"
	EventNeedsVerify  = "needs_verification"
	EventHeld         = "held"
	EventCooling      = "cooling"
	EventActive       = "active"
	EventHandedOff    = "handed_off"
	EventPoolSpent    = "pool_spent"
	EventEnabled      = "enabled"
	EventDisabled     = "disabled"
	EventPriority     = "priority"
	EventRemoved      = "removed"
	EventSignInFailed = "sign_in_failed"
	EventUnknownModel = "unknown_model"
	// EventUsageUnreadable: the provider's usage report no longer reads.
	EventUsageUnreadable = "usage_unreadable"
	EventPrimed          = "primed"
	EventPrimeFailed     = "prime_failed"
	EventReset           = "reset"
	EventThresholds      = "thresholds"
)

const (
	cooldownBase = 30 * time.Second
	cooldownCap  = 30 * time.Minute
)

// ResetSameWithin merges resets several stops told for the same moment.
const ResetSameWithin = 5 * time.Minute

const resetsKept = 8

// Observe records how an attempt on account ended.
func Observe(spec *Spec, st State, name, model string, outcome Outcome, job string, now time.Time) (State, []Event) {
	st = st.Clone()
	account := st.Account(name)
	event := Event{At: now, Account: name, Model: model, Job: job, Text: outcome.Message}
	switch outcome.Kind {
	case KindSuccess:
		account.Streak = 0
		st.Accounts[name] = account
		return st, nil
	case KindQuota:
		group := outcome.QuotaGroup
		if group == "" {
			group = spec.groupOf(model)
		}
		until := outcome.ResetsAt
		if until.IsZero() {
			until = now.Add(time.Hour)
		}
		state := account.Groups[group]
		if until.After(state.HeldUntil) || !now.Before(state.HeldUntil) {
			state.HeldUntil, state.Stop, state.Model = until.UTC(), outcome.Message, model
		}
		state.HeldAt = now.UTC()
		state.FreeSince, state.FreeReads = time.Time{}, 0
		if outcome.ResetObserved() {
			state.Resets = AddReset(state.Resets, Reset{At: until.UTC(), Told: now})
		}
		account.Groups[group] = state
		event.Kind, event.Group, event.Until = EventHeld, group, state.HeldUntil
	case KindSignIn:
		if account.NeedsSignIn.IsZero() {
			account.NeedsSignIn = now
		}
		event.Kind = EventNeedsSignIn
	case KindVerification:
		account.NeedsVerification = &Verification{Since: now, URL: outcome.VerificationURL}
		event.Kind = EventNeedsVerify
	case KindBusy:
		streak, until := CooldownDeadline(account.Streak, outcome.RetryDelay, now)
		account.Streak = streak
		if until.After(account.CooldownUntil) || !now.Before(account.CooldownUntil) {
			account.CooldownUntil, account.CooldownReason = until, outcome.Message
		}
		event.Kind, event.Until = EventCooling, account.CooldownUntil
	default:
		return st, nil
	}
	st.Accounts[name] = account
	return st, []Event{event}
}

// CooldownDeadline returns the busy streak and when the cooldown ends.
func CooldownDeadline(streak int, retry time.Duration, now time.Time) (int, time.Time) {
	if retry > 0 {
		return 0, now.Add(min(retry, cooldownCap))
	}
	streak++
	wait := cooldownCap
	if streak <= 7 {
		wait = min(cooldownBase<<(streak-1), cooldownCap)
	}
	return streak, now.Add(wait)
}

// AddReset keeps a reset told, once: several stops telling the same moment
// keep the earliest telling, which says how far ahead it was told.
func AddReset(resets []Reset, reset Reset) []Reset {
	resets = slices.DeleteFunc(slices.Clone(resets), func(r Reset) bool {
		gap := r.At.Sub(reset.At)
		same := gap < ResetSameWithin && gap > -ResetSameWithin
		if same && r.Told.Before(reset.Told) {
			reset.Told = r.Told
		}
		return same
	})
	resets = append(resets, reset)
	slices.SortFunc(resets, func(a, b Reset) int { return a.At.Compare(b.At) })
	if len(resets) > resetsKept {
		resets = resets[len(resets)-resetsKept:]
	}
	return resets
}

// SignedIn clears what kept the account from running.
func SignedIn(st State, name string) State {
	st = st.Clone()
	account := st.Account(name)
	account.NeedsSignIn, account.NeedsVerification = time.Time{}, nil
	account.UsageRetryAt, account.UsageRetryStreak = time.Time{}, 0
	for group, gs := range account.Groups {
		if gs.Prime != nil && (gs.Prime.Failures > 0 || gs.Prime.Error != "") {
			gs.Prime.Failures, gs.Prime.FailedAt, gs.Prime.Error = 0, time.Time{}, ""
			if gs.Prime.Empty() {
				gs.Prime = nil
			}
			account.Groups[group] = gs
		}
	}
	st.Accounts[name] = account
	return st
}
