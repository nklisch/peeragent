package agypool

import (
	"time"

	"github.com/nklisch/peeragent/internal/accountpool"
	"github.com/nklisch/peeragent/internal/gemini"
)

// How a decision was reached.
const (
	ReasonActive  = accountpool.ReasonActive
	ReasonNext    = accountpool.ReasonNext
	ReasonResumed = accountpool.ReasonResumed
	ReasonPinned  = accountpool.ReasonPinned
)

// Decision is the account an attempt takes, or the pool's refusal.
type Decision struct {
	Account string
	Reason  string
	From    string
	Why     string
	Refusal *gemini.Refusal
}

// Choose picks the account for an attempt on req.Model.
func Choose(cfg Config, st State, req Request, now time.Time) Decision {
	d := accountpool.Choose(Spec, cfg, st, req, now)
	return Decision{
		Account: d.Account,
		Reason:  d.Reason,
		From:    d.From,
		Why:     d.Why,
		Refusal: toGeminiRefusal(d.Refusal),
	}
}

// NextReset is the soonest reset still ahead that the pool knows for one
// account and group.
func NextReset(resets []Reset, now time.Time) (time.Time, bool) {
	return accountpool.NextReset(resets, now)
}

// Take applies a decision: a move to the next account makes it the group's
// active account, and the account chosen is marked used.
func Take(st State, model string, decision Decision, job string, now time.Time) (State, []Event) {
	return accountpool.Take(Spec, st, model, accountpool.Decision{
		Account: decision.Account,
		Reason:  decision.Reason,
		From:    decision.From,
		Why:     decision.Why,
	}, job, now)
}

func toGeminiRefusal(r *accountpool.Refusal) *gemini.Refusal {
	if r == nil {
		return nil
	}
	return &gemini.Refusal{
		Kind:     gemini.Kind(r.Kind),
		Message:  r.Message,
		ResetsAt: r.ResetsAt,
		Scope:    r.Scope,
	}
}
