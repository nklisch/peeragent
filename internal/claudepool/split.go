package claudepool

import (
	"cmp"
	"errors"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/nklisch/peeragent/internal/accountpool"
)

// Keep resumed sessions on their account for a week. Only the last hour of
// activity counts toward load, as in the distributed session router.
const pinLifetime = 7 * 24 * time.Hour

func (s Store) SetSplit(split accountpool.ClaudeSplit) error {
	if split.Across < 1 || split.Top != 0 && split.Top < split.Across {
		return errors.New("choose at least one account and a priority range at least as large as the split")
	}
	return s.Update(time.Now().UTC(), func(cfg *accountpool.Config, st *accountpool.State) ([]accountpool.Event, error) {
		cfg.ClaudeSplit = split
		if !split.Enabled {
			st.ClaudeSessions = nil
		}
		return nil, nil
	})
}

// A fixed priority range counts distinct subscriptions before testing usage.
// With no cutoff, check eligibility first so unavailable rows use no places.
func (s Store) splitAccounts(accounts []Account, top int) []Account {
	var ranked []Account
	for _, a := range accounts {
		if a.Enabled && a.Automatic && !a.Canceled {
			ranked = append(ranked, a)
		}
	}
	slices.SortStableFunc(ranked, func(a, b Account) int { return cmp.Compare(a.Priority, b.Priority) })
	if top == 0 {
		return ranked
	}
	seen := map[string]bool{}
	out := ranked[:0]
	for _, a := range ranked {
		if len(out) >= top {
			break
		}
		if id := s.identityOf(a.Name); id != "" {
			if seen[id] {
				continue
			}
			seen[id] = true
		}
		out = append(out, a)
	}
	return out
}

func (s Store) splitMembers(ranked []Account, family string, split accountpool.ClaudeSplit, tried map[string]bool) []Account {
	var members []Account
	seen := map[string]bool{}
	for _, a := range ranked {
		if len(members) >= split.Across {
			break
		}
		if tried[a.Name] || !a.available(family, false) {
			continue
		}
		// A fixed range was deduplicated when ranked. In the full pool,
		// only read profiles until we have enough usable subscriptions.
		if split.Top == 0 {
			if id := s.identityOf(a.Name); id != "" {
				if seen[id] {
					continue
				}
				seen[id] = true
			}
		}
		members = append(members, a)
	}
	return members
}

// Room is the fraction still usable before this window's configured stop.
func (a Account) room(w accountpool.Window, pinned bool) float64 {
	if pinned || w.Window == "5h" && a.SkipShort {
		return w.Fraction
	}
	return w.Fraction - float64(100-a.Limits[w.Window])/100
}

// Give each eligible member a session before adding a second one.
// Within each group prefer more room per session without moving warm pins.
func splitChoice(members []Account, family string, load map[string]int) string {
	best, score := "", -1.0
	unused := slices.ContainsFunc(members, func(a Account) bool { return load[a.Name] == 0 })
	for _, a := range members {
		if unused && load[a.Name] > 0 {
			continue
		}
		room := 1.0
		for _, w := range a.Groups[0].Quota.Windows {
			if !model(w.Window) || w.Window == family {
				room = min(room, a.room(w, false))
			}
		}
		if share := room / float64(load[a.Name]+1); share > score {
			best, score = a.Name, share
		}
	}
	return best
}

func recentLoad(sessions map[string]accountpool.ClaudeSession, now time.Time) map[string]int {
	load := map[string]int{}
	for _, p := range sessions {
		if now.Sub(p.Seen) <= time.Hour {
			load[p.Account]++
		}
	}
	return load
}

func (v View) splitOrder(ranked []Account, family string) accountpool.SpendOrder {
	order := accountpool.SpendOrder{Group: family}
	used := map[string]bool{}
	var rest []accountpool.Place
	for _, a := range ranked {
		used[a.Name] = true
		p := accountpool.Place{Name: a.Name, State: "ready", Reason: "standby"}
		switch {
		case !a.available(family, false):
			p = accountpool.Unavailable(a.AccountStatus, "spent", a.blockedUntil(family, false))
			if p.State == "spent" && a.available(general, false) {
				p.Reason = family + " limit until"
			}
			rest = append(rest, p)
			continue
		case a.Name == v.Routes[family]:
			p.Reason = "split · next new session"
		case slices.Contains(v.Members[family], a.Name):
			p.Reason = "split"
		}
		order.Entries = append(order.Entries, p)
	}
	for _, a := range v.Accounts {
		if used[a.Name] {
			continue
		}
		if a.available(family, false) {
			order.Entries = append(order.Entries, accountpool.Place{Name: a.Name, State: "ready", Reason: "outside split"})
		} else {
			rest = append(rest, accountpool.Unavailable(a.AccountStatus, "spent", a.blockedUntil(family, false)))
		}
	}
	order.Finish(rest)
	return order
}

// Count concurrent starts before a response completes, but save only
// successful turns. A force rebalance supersedes older in-flight choices.
type starts struct {
	mu      sync.Mutex
	pending map[string]accountpool.ClaudeSession
}

func (b *starts) choose(v View, members []Account, sessions map[string]accountpool.ClaudeSession, tried map[string]bool, id, family string, now time.Time, turn bool) (string, func()) {
	b.mu.Lock()
	defer b.mu.Unlock()
	load := recentLoad(sessions, now)
	pin := sessions[id]
	for key, p := range b.pending {
		old := sessions[key]
		if old.Seen.After(p.Seen) {
			continue
		}
		if now.Sub(old.Seen) <= time.Hour {
			load[old.Account]--
		}
		load[p.Account]++
		if key == id {
			pin = p
		}
	}
	name := pin.Account
	if name == "" || tried[name] || now.Sub(pin.Seen) > pinLifetime || v.Choose(family, name, "") != name {
		name = splitChoice(members, family, load)
	}
	if name == "" || !turn || id == "" {
		return name, nil
	}
	if b.pending == nil {
		b.pending = map[string]accountpool.ClaudeSession{}
	}
	res := accountpool.ClaudeSession{Account: name, Family: family, Seen: now}
	b.pending[id] = res
	return name, func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		if b.pending[id] == res {
			delete(b.pending, id)
		}
	}
}

func saveSession(st *accountpool.State, id string, pin accountpool.ClaudeSession) {
	if st.ClaudeSessions == nil {
		st.ClaudeSessions = map[string]accountpool.ClaudeSession{}
	}
	maps.DeleteFunc(st.ClaudeSessions, func(_ string, p accountpool.ClaudeSession) bool {
		return pin.Seen.Sub(p.Seen) > pinLifetime
	})
	if !st.ClaudeSessions[id].Seen.After(pin.Seen) {
		st.ClaudeSessions[id] = pin
	}
}
