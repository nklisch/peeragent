package claudepool

import (
	"errors"
	"maps"
	"slices"
	"time"

	"github.com/nklisch/peeragent/internal/accountpool"
	"github.com/nklisch/peeragent/internal/claude"
)

// RebalanceSummary contains counts only. No session identities leave the pool.
type RebalanceSummary struct {
	Moved       int            `json:"moved"`
	Kept        int            `json:"kept"`
	Assigned    int            `json:"assigned"`
	Unavailable int            `json:"unavailable"`
	Counts      map[string]int `json:"counts"`
}

// Rebalance is a single operator action. Previewing leaves every pin intact.
// Recompute under the pool lock so changed availability wins at confirmation.
func (s Store) Rebalance(apply bool) (RebalanceSummary, error) {
	var result RebalanceSummary
	live, err := claude.LiveSessions()
	if err != nil {
		return result, err
	}
	plan := func(cfg accountpool.Config, st *accountpool.State) error {
		if !cfg.ClaudeSplit.Enabled {
			return errors.New("apply split mode before rebalancing")
		}
		now := time.Now().UTC()
		v := snapshot(cfg, *st, now)
		ranked := s.splitAccounts(v.Accounts, cfg.ClaudeSplit.Top)
		result = s.distributeSessions(ranked, cfg.ClaudeSplit, st, live, now)
		return nil
	}
	if !apply {
		cfg, st, err := s.Load()
		if err != nil {
			return result, err
		}
		err = plan(cfg, &st)
	} else {
		err = s.Update(time.Now().UTC(), func(cfg *accountpool.Config, st *accountpool.State) ([]accountpool.Event, error) {
			return nil, plan(*cfg, st)
		})
	}
	return result, err
}

func (s Store) distributeSessions(ranked []Account, split accountpool.ClaudeSplit, st *accountpool.State, live []string, now time.Time) RebalanceSummary {
	result := RebalanceSummary{Counts: map[string]int{}}
	active := map[string]bool{}
	for _, session := range live {
		active[digest(session)] = true
	}
	for id, p := range st.ClaudeSessions {
		if now.Sub(p.Seen) <= time.Hour {
			active[id] = true
		}
	}
	groups := map[string][]string{}
	for _, id := range slices.Sorted(maps.Keys(active)) {
		family := st.ClaudeSessions[id].Family
		if family == "" {
			family = general
		}
		groups[family] = append(groups[family], id)
	}
	// Give model-specific sessions their places first. New live sessions
	// have no known family, so they fill gaps using shared limits.
	for _, family := range []string{"opus", "sonnet", "haiku", general} {
		ids := groups[family]
		if len(ids) == 0 {
			continue
		}
		members := s.splitMembers(ranked, family, split, nil)
		if len(members) == 0 {
			result.Unavailable += len(ids)
			continue
		}
		// Calculate the target distribution first, then keep every warm
		// session that already fits it. Repeating the action causes no churn.
		remaining := map[string]int{}
		for range ids {
			name := splitChoice(members, family, result.Counts)
			remaining[name]++
			result.Counts[name]++
		}
		assign := func(id, name string) {
			remaining[name]--
			st.ClaudeSessions[id] = accountpool.ClaudeSession{Account: name, Family: family, Seen: now}
		}
		if st.ClaudeSessions == nil {
			st.ClaudeSessions = map[string]accountpool.ClaudeSession{}
		}
		var move []string
		for _, id := range ids {
			name := st.ClaudeSessions[id].Account
			if remaining[name] > 0 {
				assign(id, name)
				result.Kept++
			} else {
				move = append(move, id)
			}
		}
		for _, id := range move {
			if st.ClaudeSessions[id].Account == "" {
				result.Assigned++
			} else {
				result.Moved++
			}
			for _, a := range members {
				if remaining[a.Name] > 0 {
					assign(id, a.Name)
					break
				}
			}
		}
	}
	return result
}
