package accountpool

import (
	"slices"
	"strings"
	"time"
)

// WeekLength is the length of a weekly quota window.
const WeekLength = 7 * 24 * time.Hour

// SlotPlan is one quota group's staggered weekly start schedule.
type SlotPlan struct {
	Group           string        `json:"group"`
	Label           string        `json:"label"`
	Accounts        int           `json:"accounts"`
	Spacing         time.Duration `json:"spacing"`
	Slots           []AccountSlot `json:"slots"`
	WeekEndHold     time.Duration `json:"week_end_hold"`
	ConvergenceHold time.Duration `json:"convergence_hold"`
	NextPrime       *AccountSlot  `json:"next_prime,omitempty"`
}

// AccountSlot is one account's place in a group's stagger plan.
type AccountSlot struct {
	Account     string        `json:"account"`
	Priority    int           `json:"priority"`
	WeekStarted time.Time     `json:"week_started,omitzero"`
	WeekEnds    time.Time     `json:"week_ends,omitzero"`
	NextSlot    time.Time     `json:"next_slot,omitzero"`
	Hold        time.Duration `json:"hold"`
	HeldUntil   time.Time     `json:"held_until,omitzero"`
	DueNow      bool          `json:"due_now,omitempty"`
}

// EnabledAutomatic returns the pool's enabled automatic accounts in config order.
func EnabledAutomatic(cfg Config) []Account {
	var out []Account
	for _, account := range cfg.Accounts {
		if account.Enabled && account.Automatic {
			out = append(out, account)
		}
	}
	return out
}

func slotSpacing(n int) time.Duration {
	if n <= 0 {
		return 0
	}
	return WeekLength / time.Duration(n)
}

// WeeklyStart returns an account's currently running weekly window (start and
// end) for group at now.
func (a AccountState) WeeklyStart(spec *Spec, group string, now time.Time) (start, end time.Time, running bool) {
	if reset, ok := a.WeeklyReset(spec, group, now); ok {
		return reset.Add(-WeekLength).UTC(), reset.UTC(), true
	}
	if p := a.Groups[group].Prime; p != nil && !p.PrimedAt.IsZero() && spec.quotaReadable() {
		weekEnd := p.PrimedAt.Add(WeekLength).UTC()
		if weekEnd.After(now) {
			return p.PrimedAt.UTC(), weekEnd, true
		}
	}
	return time.Time{}, time.Time{}, false
}

// SlotHoldUntil returns when an unstarted enabled automatic account may start
// a weekly window under the simulated stagger rule.
func SlotHoldUntil(spec *Spec, cfg Config, st State, group, name string, now time.Time) time.Time {
	return slotHoldUntil(spec, cfg, st, group, name, now, nil)
}

func slotHoldUntil(spec *Spec, cfg Config, st State, group, name string, now time.Time, tried map[string]bool) time.Time {
	if !spec.quotaReadable() {
		return time.Time{}
	}
	enabled := EnabledAutomatic(cfg)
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
	if _, _, running := st.Account(name).WeeklyStart(spec, group, now); running {
		return time.Time{}
	}
	var latest time.Time
	covered := false
	for _, other := range enabled {
		if other.Name == name {
			continue
		}
		if start, _, running := st.Account(other.Name).WeeklyStart(spec, group, now); running {
			if start.After(latest) {
				latest = start
			}
			if spec.SoftSlots && !tried[other.Name] && st.Account(other.Name).AvailableFor(spec, other, group, now, true) {
				covered = true
			}
		}
	}
	if latest.IsZero() || (spec.SoftSlots && !covered) {
		return time.Time{}
	}
	slot := latest.Add(slotSpacing(len(enabled))).UTC()
	if now.Before(slot) {
		return slot
	}
	return time.Time{}
}

// PlanGroup computes a quota group's slot plan under the simulated stagger rule.
func PlanGroup(spec *Spec, cfg Config, st State, group string, now time.Time) SlotPlan {
	now = now.UTC()
	enabled := EnabledAutomatic(cfg)
	plan := SlotPlan{
		Group:    group,
		Label:    spec.groupLabel(group),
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
		state := st.Account(account.Name)
		start, end, running := state.WeeklyStart(spec, group, now)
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
			blocked: state.SignInBlocked() || spec.SoftSlots && !state.AvailableFor(spec, account, group, now, true),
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

	cursor := latestStart
	nextReady := make([]time.Time, len(items))
	for i, item := range items {
		slot := item.readyAt
		if !cursor.IsZero() {
			if spaced := cursor.Add(plan.Spacing); spaced.After(slot) {
				slot = spaced
			}
		}
		actualHold := SlotHoldUntil(spec, cfg, st, group, item.account.Name, now)
		if spec.SoftSlots && !item.running && !item.blocked && actualHold.IsZero() && i == 0 {
			slot = now
		}
		hold := slot.Sub(item.readyAt)
		if hold < 0 {
			hold = 0
		}
		as := AccountSlot{
			Account:     item.account.Name,
			Priority:    item.account.Priority,
			WeekStarted: item.started,
			WeekEnds:    item.ends,
			NextSlot:    slot.UTC(),
			Hold:        hold,
			HeldUntil:   actualHold,
			DueNow:      !item.running && (!spec.SoftSlots || !item.blocked) && actualHold.IsZero() && !slot.After(now),
		}
		plan.Slots = append(plan.Slots, as)
		if item.running {
			plan.WeekEndHold += hold
		}
		cursor = slot
		nextReady[i] = slot.Add(WeekLength)
	}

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

	plan.NextPrime = pickNextPrime(spec, cfg, st, group, plan.Slots, now)
	return plan
}

// PlanGroupMinHold computes the hold-minimising slot plan for comparison.
func PlanGroupMinHold(spec *Spec, cfg Config, st State, group string, now time.Time) SlotPlan {
	now = now.UTC()
	enabled := EnabledAutomatic(cfg)
	plan := SlotPlan{
		Group:    group,
		Label:    spec.groupLabel(group),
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
		state := st.Account(account.Name)
		start, end, running := state.WeeklyStart(spec, group, now)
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
			blocked: state.SignInBlocked(),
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
	plan.ConvergenceHold = plan.WeekEndHold
	plan.NextPrime = pickNextPrime(spec, cfg, st, group, plan.Slots, now)
	return plan
}

func pickNextPrime(spec *Spec, cfg Config, st State, group string, slots []AccountSlot, now time.Time) *AccountSlot {
	for i := range slots {
		slot := slots[i]
		state := st.Account(slot.Account)
		if state.SignInBlocked() {
			continue
		}
		if p := state.Groups[group].Prime; p != nil && p.ExhaustedFor(spec, cfg, st, slot.Account, group, now) && slot.WeekEnds.IsZero() {
			continue
		}
		cp := slot
		return &cp
	}
	return nil
}

// SlotFor finds an account's entry in plan.
func (p SlotPlan) SlotFor(name string) (AccountSlot, bool) {
	for _, s := range p.Slots {
		if s.Account == name {
			return s, true
		}
	}
	return AccountSlot{}, false
}
