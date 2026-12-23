package claudepool

import (
	"cmp"
	"math"
	"slices"
	"time"

	"github.com/nklisch/peeragent/internal/accountpool"
)

// What the page advises for one saved reset.
const (
	ResetNow     = "now"
	ResetWait    = "wait"
	ResetUnknown = "unknown"

	// A reset gives back what is used, so a nearly spent limit is worth one.
	resetWorth = 90
	// Close to its expiry, giving back a part beats losing the reset.
	resetLastCall      = 6 * time.Hour
	resetLastCallWorth = 20

	// A refill leaves a week nearly empty. Ordinary use cannot free half a
	// week, nor burn it between two usage reads.
	refilledRoom = 0.5
)

// ResetChoice is one saved reset in the order that wastes least.
type ResetChoice struct {
	Name string `json:"name"`
	// Reset is its position in the account's saved resets.
	Reset  int    `json:"reset"`
	Advice string `json:"advice"`
	// Window is the limit the advice rests on, Used its used percent and
	// RefillsAt when that limit refills by itself.
	Window    string    `json:"window,omitempty"`
	Used      int       `json:"used"`
	RefillsAt time.Time `json:"refills_at,omitzero"`
	ExpiresAt time.Time `json:"expires_at,omitzero"`
}

// SavedSummary counts each subscription once, however many rows sign in to it.
type SavedSummary struct {
	Total    int           `json:"total"`
	Accounts int           `json:"accounts"`
	Order    []ResetChoice `json:"order"`
	// Unread names one row of each subscription with no answer to show.
	Unread []string `json:"unread,omitempty"`
}

// resetWindow is the pool's name for a limit a grant clears.
func resetWindow(clears string) string {
	switch clears {
	case "five_hour":
		return "5h"
	case "seven_day":
		return "weekly"
	case "seven_day_overage_included", "seven_day_fable":
		return "fable"
	case "seven_day_opus":
		return "opus"
	case "seven_day_sonnet":
		return "sonnet"
	case "seven_day_haiku":
		return "haiku"
	}
	return ""
}

// choice advises on one reset from the limit it refills: the shared week
// when it covers it, otherwise the fullest one it names.
func (a Account) choice(i int, now time.Time) ResetChoice {
	r := a.SavedResets.Resets[i]
	c := ResetChoice{Name: a.Name, Reset: i, Advice: ResetUnknown, ExpiresAt: r.ExpiresAt}
	q := a.Groups[0].Quota
	if q == nil || q.Stale {
		return c
	}
	var best *accountpool.Window
	for _, key := range r.Clears {
		name := resetWindow(key)
		j := slices.IndexFunc(q.Windows, func(w accountpool.Window) bool { return name != "" && w.Window == name })
		if j < 0 {
			continue
		}
		w := &q.Windows[j]
		if best == nil || w.Window == "weekly" || best.Window != "weekly" && w.Fraction < best.Fraction {
			best = w
		}
	}
	if best == nil {
		return c
	}
	c.Window, c.RefillsAt = best.Window, best.ResetAt
	c.Used = int(math.Round((1 - best.Fraction) * 100))
	lastCall := !r.ExpiresAt.IsZero() && r.ExpiresAt.Sub(now) < resetLastCall
	if !r.Paused && (c.Used >= resetWorth || lastCall && c.Used >= resetLastCallWorth) {
		c.Advice = ResetNow
	} else {
		c.Advice = ResetWait
	}
	return c
}

// summarize marks rows that share a subscription and orders its resets once.
// subscription maps a row to a private identity that never leaves the store.
func (v *View) summarize(subscription func(string) string, now time.Time) {
	shared := map[string][]int{}
	var keys []string
	for i, a := range v.Accounts {
		key := subscription(a.Name)
		if key == "" {
			key = "row " + a.Name
		}
		if shared[key] == nil {
			keys = append(keys, key)
		}
		shared[key] = append(shared[key], i)
	}
	s := SavedSummary{Order: []ResetChoice{}}
	for _, key := range keys {
		rows := shared[key]
		best := rows[0]
		for _, i := range rows {
			for _, j := range rows {
				if i != j {
					v.Accounts[i].SameAs = append(v.Accounts[i].SameAs, v.Accounts[j].Name)
				}
			}
			// The newest answer speaks for the subscription.
			a, b := v.Accounts[i].SavedResets, v.Accounts[best].SavedResets
			if a != nil && (b == nil || a.ReadAt.After(b.ReadAt)) {
				best = i
			}
		}
		a := v.Accounts[best]
		if a.SavedResets == nil || a.SavedResets.ReadAt.IsZero() {
			if slices.ContainsFunc(rows, func(i int) bool { return v.Accounts[i].Enabled }) {
				s.Unread = append(s.Unread, a.Name)
			}
			continue
		}
		if len(a.SavedResets.Resets) == 0 {
			continue
		}
		s.Accounts++
		for i, r := range a.SavedResets.Resets {
			s.Total += r.Left
			s.Order = append(s.Order, a.choice(i, now))
		}
	}
	rank := map[string]int{ResetNow: 0, ResetWait: 1, ResetUnknown: 2}
	slices.SortStableFunc(s.Order, func(a, b ResetChoice) int {
		if n := cmp.Compare(rank[a.Advice], rank[b.Advice]); n != 0 {
			return n
		}
		if a.Advice == ResetNow {
			// The capacity a reset adds lasts until the limit's own refill.
			worth := func(c ResetChoice) float64 { return float64(c.Used) * max(0, c.RefillsAt.Sub(now).Hours()) }
			return cmp.Compare(worth(b), worth(a))
		}
		// The rest wait for use, so the first to expire comes first.
		if n := a.ExpiresAt.Compare(b.ExpiresAt); n != 0 {
			return n
		}
		return cmp.Compare(b.Used, a.Used)
	})
	v.Saved = &s
}

// refilledHolds names the provider holds a refill has made obsolete: one
// that ends with a week's own reset, while a current reading finds most of
// that week free. Only a spent reset empties a week before that moment.
func (a Account) refilledHolds() []string {
	q := a.Groups[0].Quota
	if q == nil || q.Stale {
		return nil
	}
	var keys []string
	for key, until := range a.Holds {
		for _, w := range q.Windows {
			gap := until.Sub(w.ResetAt).Abs()
			if (w.Window == key || key == general && w.Window == "weekly") && w.Fraction >= refilledRoom && gap < accountpool.ResetSameWithin {
				keys = append(keys, key)
				break
			}
		}
	}
	return keys
}

// ReleaseRefilled lifts obsolete holds, so a reset spent on claude.ai puts
// the account back to work without waiting for its usual refill.
func (s Store) ReleaseRefilled(v View, now time.Time) error {
	if !slices.ContainsFunc(v.Accounts, func(a Account) bool { return len(a.refilledHolds()) > 0 }) {
		return nil
	}
	return s.Update(now, func(cfg *accountpool.Config, st *accountpool.State) ([]accountpool.Event, error) {
		current := snapshot(*cfg, *st, now)
		*st = st.Clone()
		for _, a := range current.Accounts {
			state := st.Account(a.Name)
			for _, key := range a.refilledHolds() {
				g := state.Groups[key]
				g.HeldUntil, g.Stop = time.Time{}, ""
				state.Groups[key] = g
				st.Accounts[a.Name] = state
			}
		}
		return nil, nil
	})
}
