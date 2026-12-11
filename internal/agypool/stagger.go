package agypool

import (
	"time"

	"github.com/nklisch/peeragent/internal/accountpool"
)

// WeekLength is the length of Antigravity's weekly quota window.
const WeekLength = accountpool.WeekLength

// PlanGroup computes a quota group's slot plan under the simulated stagger rule.
func PlanGroup(cfg Config, st State, group string, now time.Time) SlotPlan {
	return accountpool.PlanGroup(Spec, cfg, st, group, now)
}

// PlanGroupMinHold computes the hold-minimising slot plan for comparison.
func PlanGroupMinHold(cfg Config, st State, group string, now time.Time) SlotPlan {
	return accountpool.PlanGroupMinHold(Spec, cfg, st, group, now)
}
