package agypool

import (
	"slices"
	"strings"
	"time"
)

// WeekLength is the length of Antigravity's weekly quota window.
const WeekLength = 7 * 24 * time.Hour

// SlotPlan is one quota group's staggered weekly start schedule, computed
// purely from each enabled automatic account's current weekly window and N.
type SlotPlan struct {
	Group    string        `json:"group"`
	Label    string        `json:"label"`
	Accounts int           `json:"accounts"`
	Spacing  time.Duration `json:"spacing"`
	Slots    []AccountSlot `json:"slots"`
	// WeekEndHold is the sum of holds past a running week's end in this cycle.
	WeekEndHold time.Duration `json:"week_end_hold"`
	// ConvergenceHold is the total hold past week ends across cycles until the
	// spacing settles at 7/N days.
	ConvergenceHold time.Duration `json:"convergence_hold"`
	// NextPrime is the earliest enabled account that will need priming next.
	NextPrime *AccountSlot `json:"next_prime,omitempty"`
}

// AccountSlot is one account's place in a group's stagger plan.
type AccountSlot struct {
	Account     string    `json:"account"`
	Priority    int       `json:"priority"`
	WeekStarted time.Time `json:"week_started,omitzero"`
	WeekEnds    time.Time `json:"week_ends,omitzero"`
	NextSlot    time.Time `json:"next_slot,omitzero"`
	// Hold is how long the account waits past its week end (or past now when
	// unstarted) before its next slot.
	Hold time.Duration `json:"hold"`
	// HeldUntil is set while the account has no running week and is currently
	// held out of unpinned choices until its slot arrives.
	HeldUntil time.Time `json:"held_until,omitzero"`
	// DueNow says the account has no running week and its slot has arrived.
	DueNow bool `json:"due_now,omitempty"`
}

// enabledAutomatic returns the pool's enabled automatic accounts in config
// order. Disabled and manual accounts are left out of the stagger.
func enabledAutomatic(cfg Config) []Account {
	var out []Account
	for _, account := range cfg.Accounts {
		if account.Enabled && account.Automatic {
			out = append(out, account)
		}
	}
	return out
}

// slotSpacing is 7/N days for N enabled automatic accounts.
func slotSpacing(n int) time.Duration {
	if n <= 0 {
		return 0
	}
	return WeekLength / time.Duration(n)
}

// weeklyStart returns an account's currently running weekly window (start and
// end) for group at now. It reads agy's latest weekly reading first, and falls
// back to a successful priming timestamp within the last week so a freshly
// primed account is never primed a second time before agy reports fraction < 1.
func (a AccountState) weeklyStart(group string, now time.Time) (start, end time.Time, running bool) {
	if reset, ok := a.weeklyReset(group, now); ok {
		return reset.Add(-WeekLength).UTC(), reset.UTC(), true
	}
	if p := a.Groups[group].Prime; p != nil && !p.PrimedAt.IsZero() && QuotaReadable() {
		weekEnd := p.PrimedAt.Add(WeekLength).UTC()
		if weekEnd.After(now) {
			return p.PrimedAt.UTC(), weekEnd, true
		}
	}
	return time.Time{}, time.Time{}, false
}

// slotHoldUntil returns when an unstarted enabled automatic account may start
// a weekly window under the simulated stagger rule: once 7/N days have passed
// since the latest weekly start among the group's other enabled automatic
// accounts. Returns zero if the account already has a running week, if it is
// disabled or manual, if no other enabled automatic account has a running week,
// or if its slot has already passed.
func slotHoldUntil(cfg Config, st State, group, name string, now time.Time) time.Time {
	if !QuotaReadable() {
		return time.Time{}
	}
	enabled := enabledAutomatic(cfg)
	if len(enabled) <= 1 {
		return time.Time{}
	}
	inPool := false
	for _, account := range enabled {
		if account.Name == name {
			inPool = true
			break
		}
	}
	if !inPool {
		return time.Time{}
	}
	if _, _, running := st.account(name).weeklyStart(group, now); running {
		return time.Time{}
	}
	var latest time.Time
	for _, other := range enabled {
		if other.Name == name {
			continue
		}
		if start, _, running := st.account(other.Name).weeklyStart(group, now); running && start.After(latest) {
			latest = start
		}
	}
	if latest.IsZero() {
		return time.Time{}
	}
	slot := latest.Add(slotSpacing(len(enabled))).UTC()
	if now.Before(slot) {
		return slot
	}
	return time.Time{}
}

// PlanGroup computes a quota group's slot plan under the simulated stagger
// rule: each enabled automatic account may start its next weekly window once
// 7/N days have passed since the previous weekly start in the group.
func PlanGroup(cfg Config, st State, group string, now time.Time) SlotPlan {
	now = now.UTC()
	enabled := enabledAutomatic(cfg)
	plan := SlotPlan{
		Group:    group,
		Label:    GroupLabel(group),
		Accounts: len(enabled),
		Spacing:  slotSpacing(len(enabled)),
		Slots:    []AccountSlot{},
	}
	if len(enabled) == 0 {
		return plan
	}
	type entry struct {
		account Account
		started time.Time
		ends    time.Time
		running bool
		readyAt time.Time
		blocked bool
	}
	var items []entry
	var latestStart time.Time
	for _, account := range enabled {
		state := st.account(account.Name)
		start, end, running := state.weeklyStart(group, now)
		readyAt := now
		if running {
			readyAt = end
			if start.After(latestStart) {
				latestStart = start
			}
		}
		items = append(items, entry{
			account: account,
			started: start,
			ends:    end,
			running: running,
			readyAt: readyAt,
			blocked: state.signInBlocked(),
		})
	}
	slices.SortStableFunc(items, func(a, b entry) int {
		if c := a.readyAt.Compare(b.readyAt); c != 0 {
			return c
		}
		if a.blocked != b.blocked {
			if !a.blocked {
				return -1
			}
			return 1
		}
		if a.account.Priority != b.account.Priority {
			return a.account.Priority - b.account.Priority
		}
		return strings.Compare(a.account.Name, b.account.Name)
	})

	// Walk one full cycle of N accounts.
	cursor := latestStart
	nextReady := make([]time.Time, len(items))
	for i, item := range items {
		slot := item.readyAt
		if !cursor.IsZero() {
			if spaced := cursor.Add(plan.Spacing); spaced.After(slot) {
				slot = spaced
			}
		}
		hold := slot.Sub(item.readyAt)
		if hold < 0 {
			hold = 0
		}
		actualHold := slotHoldUntil(cfg, st, group, item.account.Name, now)
		as := AccountSlot{
			Account:     item.account.Name,
			Priority:    item.account.Priority,
			WeekStarted: item.started,
			WeekEnds:    item.ends,
			NextSlot:    slot.UTC(),
			Hold:        hold,
			HeldUntil:   actualHold,
			DueNow:      !item.running && actualHold.IsZero() && !slot.After(now),
		}
		plan.Slots = append(plan.Slots, as)
		if item.running {
			plan.WeekEndHold += hold
		}
		cursor = slot
		nextReady[i] = slot.Add(WeekLength)
	}

	// Continue projecting until N consecutive accounts have zero hold (steady
	// even spacing) to measure total convergence hold past week ends.
	plan.ConvergenceHold = plan.WeekEndHold
	if len(items) > 1 {
		zeroRun := 0
		for step := 0; step < 6*len(items) && zeroRun < len(items); step++ {
			idx := step % len(items)
			ready := nextReady[idx]
			slot := ready
			if spaced := cursor.Add(plan.Spacing); spaced.After(slot) {
				slot = spaced
			}
			hold := slot.Sub(ready)
			if hold > 0 {
				plan.ConvergenceHold += hold
				zeroRun = 0
			} else {
				zeroRun++
			}
			cursor = slot
			nextReady[idx] = slot.Add(WeekLength)
		}
	}

	plan.NextPrime = pickNextPrime(cfg, st, group, plan.Slots, now)
	return plan
}

// PlanGroupMinHold computes the hold-minimising slot plan for comparison:
// places all N accounts at one even grid T0 + k*(7/N) with T0 chosen as small
// as possible so every slot is at or after its account's week end (or now).
func PlanGroupMinHold(cfg Config, st State, group string, now time.Time) SlotPlan {
	now = now.UTC()
	enabled := enabledAutomatic(cfg)
	plan := SlotPlan{
		Group:    group,
		Label:    GroupLabel(group),
		Accounts: len(enabled),
		Spacing:  slotSpacing(len(enabled)),
		Slots:    []AccountSlot{},
	}
	if len(enabled) == 0 {
		return plan
	}
	type entry struct {
		account Account
		started time.Time
		ends    time.Time
		running bool
		readyAt time.Time
		blocked bool
	}
	var items []entry
	for _, account := range enabled {
		state := st.account(account.Name)
		start, end, running := state.weeklyStart(group, now)
		readyAt := now
		if running {
			readyAt = end
		}
		items = append(items, entry{
			account: account,
			started: start,
			ends:    end,
			running: running,
			readyAt: readyAt,
			blocked: state.signInBlocked(),
		})
	}
	slices.SortStableFunc(items, func(a, b entry) int {
		if c := a.readyAt.Compare(b.readyAt); c != 0 {
			return c
		}
		if a.blocked != b.blocked {
			if !a.blocked {
				return -1
			}
			return 1
		}
		if a.account.Priority != b.account.Priority {
			return a.account.Priority - b.account.Priority
		}
		return strings.Compare(a.account.Name, b.account.Name)
	})
	var t0 time.Time
	for k, item := range items {
		anchor := item.readyAt.Add(-time.Duration(k) * plan.Spacing)
		if t0.IsZero() || anchor.After(t0) {
			t0 = anchor
		}
	}
	for k, item := range items {
		slot := t0.Add(time.Duration(k) * plan.Spacing).UTC()
		hold := slot.Sub(item.readyAt)
		if hold < 0 {
			hold = 0
		}
		var heldUntil time.Time
		if !item.running && now.Before(slot) {
			heldUntil = slot
		}
		as := AccountSlot{
			Account:     item.account.Name,
			Priority:    item.account.Priority,
			WeekStarted: item.started,
			WeekEnds:    item.ends,
			NextSlot:    slot,
			Hold:        hold,
			HeldUntil:   heldUntil,
			DueNow:      !item.running && !slot.After(now),
		}
		plan.Slots = append(plan.Slots, as)
		if item.running {
			plan.WeekEndHold += hold
		}
	}
	// Once every account takes T0 + k*spacing, the next cycle has zero hold.
	plan.ConvergenceHold = plan.WeekEndHold
	plan.NextPrime = pickNextPrime(cfg, st, group, plan.Slots, now)
	return plan
}

// pickNextPrime returns the earliest account in slots that is not sign-in
// blocked and has not exhausted priming retries for its current slot.
func pickNextPrime(cfg Config, st State, group string, slots []AccountSlot, now time.Time) *AccountSlot {
	for i := range slots {
		slot := slots[i]
		state := st.account(slot.Account)
		if state.signInBlocked() {
			continue
		}
		if p := state.Groups[group].Prime; p != nil && p.exhaustedFor(cfg, st, slot.Account, group, now) && slot.WeekEnds.IsZero() {
			continue
		}
		cp := slot
		return &cp
	}
	return nil
}

// slotFor finds an account's entry in plan.
func (p SlotPlan) slotFor(name string) (AccountSlot, bool) {
	for _, s := range p.Slots {
		if s.Account == name {
			return s, true
		}
	}
	return AccountSlot{}, false
}
