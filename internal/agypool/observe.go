package agypool

import (
	"slices"
	"time"

	"github.com/nklisch/peeragent/internal/gemini"
)

// Event is one line of events.jsonl: what the pool did and why, for the page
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
	EventPrimed       = "primed"
	EventPrimeFailed  = "prime_failed"
)

// Cooldowns after a busy stop: an explicit retry delay is honoured up to the
// cap; without one, the base doubles with each busy stop in a row up to the
// cap. A success clears the streak.
const (
	cooldownBase = 30 * time.Second
	cooldownCap  = 30 * time.Minute
)

// resetSameWithin merges resets several stops told for the same moment:
// jobs that meet one spent quota each read "Resets in ..." a little apart.
const resetSameWithin = 5 * time.Minute

// resetsKept bounds the resets kept for one account and group.
const resetsKept = 8

// Observe records how an attempt on account ended:
//
//   - success: the busy streak is cleared;
//   - quota: the model's quota group is held until the reset, and a reset agy
//     named (never the default hold) is kept;
//   - sign-in or verification: the account waits for `agy-pool login`;
//   - busy: a cooldown (cooldownDeadline);
//   - anything else changes nothing.
//
// Jobs running together on one account report in any order: a hold or a
// cooldown already in place that ends later stands, with its own reason.
func Observe(st State, name, model string, outcome gemini.Outcome, job string, now time.Time) (State, []Event) {
	st = st.clone()
	account := st.account(name)
	event := Event{At: now, Account: name, Model: model, Job: job, Text: outcome.Message}
	switch outcome.Kind {
	case gemini.KindSuccess:
		account.Streak = 0
		st.Accounts[name] = account
		return st, nil
	case gemini.KindQuota:
		group := outcome.QuotaGroup
		if group == "" {
			group = gemini.QuotaGroup(model)
		}
		until := outcome.ResetsAt
		if until.IsZero() {
			until = now.Add(time.Hour)
		}
		state := account.Groups[group]
		if until.After(state.HeldUntil) || !now.Before(state.HeldUntil) {
			state.HeldUntil, state.Stop, state.Model = until.UTC(), outcome.Message, model
		}
		if outcome.ResetObserved() {
			state.Resets = addReset(state.Resets, Reset{At: until.UTC(), Told: now})
		}
		account.Groups[group] = state
		event.Kind, event.Group, event.Until = EventHeld, group, state.HeldUntil
	case gemini.KindSignIn:
		if account.NeedsSignIn.IsZero() {
			account.NeedsSignIn = now
		}
		event.Kind = EventNeedsSignIn
	case gemini.KindVerification:
		account.NeedsVerification = &Verification{Since: now, URL: outcome.VerificationURL}
		event.Kind = EventNeedsVerify
	case gemini.KindBusy:
		streak, until := cooldownDeadline(account.Streak, outcome.RetryDelay, now)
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

// cooldownDeadline returns the busy streak and when the cooldown ends.
func cooldownDeadline(streak int, retry time.Duration, now time.Time) (int, time.Time) {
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

// addReset keeps a reset told, once: several stops telling the same moment
// keep the earliest telling, which says how far ahead it was told.
func addReset(resets []Reset, reset Reset) []Reset {
	resets = slices.DeleteFunc(slices.Clone(resets), func(r Reset) bool {
		gap := r.At.Sub(reset.At)
		same := gap < resetSameWithin && gap > -resetSameWithin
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

// SignedIn clears what kept the account from running: agy finished a sign-in
// or opened a session on it.
func SignedIn(st State, name string) State {
	st = st.clone()
	account := st.account(name)
	account.NeedsSignIn, account.NeedsVerification = time.Time{}, nil
	for group, gs := range account.Groups {
		if gs.Prime != nil && (gs.Prime.Failures > 0 || gs.Prime.Error != "") {
			gs.Prime.Failures, gs.Prime.FailedAt, gs.Prime.Error = 0, time.Time{}, ""
			if gs.Prime.empty() {
				gs.Prime = nil
			}
			account.Groups[group] = gs
		}
	}
	st.Accounts[name] = account
	return st
}
