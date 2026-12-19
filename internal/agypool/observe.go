package agypool

import (
	"time"

	"github.com/nklisch/peeragent/internal/accountpool"
	"github.com/nklisch/peeragent/internal/gemini"
)

// Event kinds.
const (
	EventAdded           = accountpool.EventAdded
	EventSignedIn        = accountpool.EventSignedIn
	EventTested          = accountpool.EventTested
	EventNeedsSignIn     = accountpool.EventNeedsSignIn
	EventNeedsVerify     = accountpool.EventNeedsVerify
	EventHeld            = accountpool.EventHeld
	EventCooling         = accountpool.EventCooling
	EventActive          = accountpool.EventActive
	EventHandedOff       = accountpool.EventHandedOff
	EventPoolSpent       = accountpool.EventPoolSpent
	EventEnabled         = accountpool.EventEnabled
	EventDisabled        = accountpool.EventDisabled
	EventPriority        = accountpool.EventPriority
	EventRemoved         = accountpool.EventRemoved
	EventSignInFailed    = accountpool.EventSignInFailed
	EventUnknownModel    = accountpool.EventUnknownModel
	EventUsageUnreadable = accountpool.EventUsageUnreadable
	EventPrimed          = accountpool.EventPrimed
	EventPrimeFailed     = accountpool.EventPrimeFailed
)

// Observe records how an attempt on account ended.
func Observe(st State, name, model string, outcome gemini.Outcome, job string, now time.Time) (State, []Event) {
	return accountpool.Observe(Spec, st, name, model, toPoolOutcome(outcome), job, now)
}

// SignedIn clears what kept the account from running.
func SignedIn(st State, name string) State {
	return accountpool.SignedIn(st, name)
}

func addReset(resets []Reset, reset Reset) []Reset {
	return accountpool.AddReset(resets, reset)
}

func toPoolOutcome(o gemini.Outcome) accountpool.Outcome {
	return accountpool.Outcome{
		Kind:            accountpool.Kind(o.Kind),
		Message:         o.Message,
		ResetsAt:        o.ResetsAt,
		ResetFrom:       o.ResetFrom,
		QuotaGroup:      o.QuotaGroup,
		RetryDelay:      o.RetryDelay,
		VerificationURL: o.VerificationURL,
	}
}
