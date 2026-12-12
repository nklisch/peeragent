package accountpool

import (
	"slices"
	"time"
)

// SpendOrder is the automatic handoff sequence for a single quota group.
// Accounts that cannot take a job follow the usable ones.
type SpendOrder struct {
	Group   string  `json:"group"`
	Entries []Place `json:"entries"`
}

type Place struct {
	Name   string    `json:"name"`
	Reason string    `json:"reason"`
	At     time.Time `json:"at,omitzero"`
	State  string    `json:"state"`
}

// Finish appends unavailable accounts by return time, then those requiring
// intervention, with disabled accounts last. Preserve configuration order on ties.
func (o *SpendOrder) Finish(rest []Place) {
	category := func(p Place) int {
		switch {
		case p.State == "disabled":
			return 3
		case p.State == "manual":
			return 2
		case p.At.IsZero():
			return 1
		default:
			return 0
		}
	}
	slices.SortStableFunc(rest, func(a, b Place) int {
		if d := category(a) - category(b); d != 0 {
			return d
		}
		return a.At.Compare(b.At)
	})
	o.Entries = append(o.Entries, rest...)
}

func Unavailable(a AccountStatus, state string, until time.Time) Place {
	p := Place{Name: a.Name, State: state}
	switch {
	case !a.Enabled:
		p.State, p.Reason = "disabled", "disabled"
	case !a.Automatic:
		p.State, p.Reason = "manual", "manual only"
	case a.SignIn != "signed_in":
		p.State, p.Reason = a.SignIn, "needs sign-in"
	case state == "waiting":
		p.Reason, p.At = "waiting for its slot", until
	case !a.CooldownUntil.IsZero() && !a.CooldownUntil.Before(until):
		p.State, p.Reason, p.At = "cooling", "cooling until", a.CooldownUntil
	case !until.IsZero():
		p.State, p.Reason, p.At = "spent", "spent until", until
	default:
		p.State, p.Reason = "unknown", "usage unavailable"
	}
	return p
}

func spendOrder(spec *Spec, cfg Config, st State, accounts []AccountStatus, index int, now time.Time) SpendOrder {
	group := spec.Groups[index]
	order := SpendOrder{Group: group}
	tried := map[string]bool{}
	// Ask again after each choice. A soft slot can open once the other
	// candidates have been tried.
	for {
		_, candidates := AutomaticCandidates(spec, cfg, st, group, tried, now)
		if len(candidates) == 0 {
			break
		}
		first := candidates[0]
		tried[first.Name] = true
		p := Place{Name: first.Name, State: "ready", Reason: "last available"}
		if len(order.Entries) == 0 {
			p.Reason = "taking work"
		}
		state := st.Account(first.Name)
		if !SlotHoldUntil(spec, cfg, st, group, first.Name, now).IsZero() {
			p.State, p.Reason = "waiting", "waiting for its slot"
		} else if len(candidates) > 1 {
			second := candidates[1]
			without := first
			without.PlannedResets = nil
			if d, _ := compareNext(spec, st, group, without, second, now); d > 0 {
				credit, _ := state.PlannedCredit(first, now)
				p.Reason, p.At = "marked credit expires", credit.ExpiresAt
			} else if len(order.Entries) > 0 {
				_, p.Reason = compareNext(spec, st, group, first, second, now)
			}
		}
		order.Entries = append(order.Entries, p)
	}
	var rest []Place
	for i := range accounts {
		a := accounts[i]
		g := &accounts[i].Groups[index]
		if !tried[a.Name] {
			until := g.HeldUntil
			if g.SlotHoldUntil.After(until) {
				until = g.SlotHoldUntil
			}
			rest = append(rest, Unavailable(a, g.State, until))
		} else if len(order.Entries) > 0 && order.Entries[0].Name == a.Name {
			g.FirstByCredit = order.Entries[0].At
		}
	}
	order.Finish(rest)
	return order
}
