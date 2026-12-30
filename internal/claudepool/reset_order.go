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
	// Unchecked names one row of each subscription with no notes yet.
	Unchecked []string `json:"unchecked,omitempty"`
	// ReadAt dates the last list that came from Claude itself.
	ReadAt time.Time `json:"read_at,omitzero"`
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

func usedPercent(w accountpool.Window) int { return int(math.Round((1 - w.Fraction) * 100)) }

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
	c.Used = usedPercent(*best)
	lastCall := !r.ExpiresAt.IsZero() && r.ExpiresAt.Sub(now) < resetLastCall
	if !r.Paused && (c.Used >= resetWorth || lastCall && c.Used >= resetLastCallWorth) {
		c.Advice = ResetNow
	} else {
		c.Advice = ResetWait
	}
	return c
}

// summarize gives every row of a subscription its notes, names the rows that
// share one, and orders the resets once.
func (v *View) summarize(groups [][]string, all map[string]SavedResets, now time.Time) {
	row := map[string]*Account{}
	for i := range v.Accounts {
		row[v.Accounts[i].Name] = &v.Accounts[i]
	}
	s := SavedSummary{Order: []ResetChoice{}}
	for _, group := range groups {
		notes, noted := newest(all, group)
		notes = notes.live(now)
		// A row with a current reading speaks for the group.
		best := row[group[0]]
		enabled := false
		for _, name := range group {
			a := row[name]
			for _, other := range group {
				if other != name {
					a.SameAs = append(a.SameAs, other)
				}
			}
			if noted {
				a.SavedResets = &notes
			}
			enabled = enabled || a.Enabled
			if q, b := a.Groups[0].Quota, best.Groups[0].Quota; q != nil && (b == nil || b.Stale && !q.Stale) {
				best = a
			}
		}
		if !noted {
			if enabled {
				s.Unchecked = append(s.Unchecked, best.Name)
			}
			continue
		}
		if s.ReadAt.IsZero() || notes.ReadAt.After(s.ReadAt) {
			s.ReadAt = notes.ReadAt
		}
		if notes.left() > 0 {
			s.Accounts++
		}
		for i, r := range notes.Resets {
			if r.Left > 0 {
				s.Total += r.Left
				s.Order = append(s.Order, best.choice(i, now))
			}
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
				g.HeldAt, g.HeldUntil = time.Time{}, time.Time{}
				g.FreeSince, g.FreeReads = time.Time{}, 0
				g.Stop = ""
				state.Groups[key] = g
				st.Accounts[a.Name] = state
			}
		}
		return nil, nil
	})
}

// MarkCleared records logins Claude Code has already given up on. A gateway
// on an older build can win every usage read without noticing one.
func (s Store) MarkCleared(v View, now time.Time) error {
	var names []string
	for _, a := range v.Accounts {
		if a.Enabled && a.SignIn == "signed_in" && clearedLogin(s.ManagedAccountDir(a.Name)) {
			names = append(names, a.Name)
		}
	}
	if len(names) == 0 {
		return nil
	}
	return s.Update(now, func(cfg *accountpool.Config, st *accountpool.State) ([]accountpool.Event, error) {
		*st = st.Clone()
		for _, name := range names {
			// Look again under the lock: a sign-in may just have finished.
			a := st.Account(name)
			if cfg.Has(name) && !a.SignInBlocked() && a.Probing(now).IsZero() && clearedLogin(s.ManagedAccountDir(name)) {
				a.NeedsSignIn = now
				st.Accounts[name] = a
			}
		}
		return nil, nil
	})
}
