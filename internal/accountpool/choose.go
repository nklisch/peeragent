package accountpool

import (
	"fmt"
	"slices"
	"strings"
	"time"
)

// Request is one attempt asking for an account.
type Request struct {
	Model  string
	Tried  []string
	Prefer string
	Only   string
}

// How a decision was reached.
const (
	ReasonActive  = "active"
	ReasonNext    = "next"
	ReasonResumed = "resumed"
	ReasonPinned  = "pinned"
)

// Decision is the account an attempt takes, or the pool's refusal.
type Decision struct {
	Account string
	Reason  string
	From    string
	Why     string
	Refusal *Refusal
}

// Choose picks the account for an attempt on req.Model.
func Choose(spec *Spec, cfg Config, st State, req Request, now time.Time) Decision {
	group := spec.groupOf(req.Model)
	tried := map[string]bool{}
	for _, name := range req.Tried {
		tried[name] = true
	}
	available := func(account Account, applyLimits bool) bool {
		return !tried[account.Name] && st.Account(account.Name).AvailableFor(spec, account, group, now, applyLimits)
	}
	if req.Only != "" {
		account, ok := cfg.Find(req.Only)
		switch {
		case !ok:
			return refuse(KindFailed, fmt.Sprintf("the account pool has no account named %s; `peeragent %s status` lists them", req.Only, spec.CommandName), ScopeAccount)
		case !account.Enabled:
			return refuse(KindFailed, fmt.Sprintf("account %s is disabled; enable it with `peeragent %s enable %s`", req.Only, spec.CommandName, req.Only), ScopeAccount)
		case available(account, false):
			return Decision{Account: account.Name, Reason: ReasonPinned}
		}
		return Decision{Refusal: refusal(spec, cfg, st, []Account{account}, group, now, ScopeAccount)}
	}

	scope, candidates := AutomaticCandidates(spec, cfg, st, group, tried, now)
	if len(scope) == 0 {
		return refuse(KindFailed, fmt.Sprintf("the account pool has no enabled automatic account; enable one with `peeragent %s enable NAME`, or pin a job with --account NAME", spec.CommandName), ScopePool)
	}
	if req.Prefer != "" {
		preferred := scope
		if spec.SoftSlots {
			preferred = candidates
		}
		for _, account := range preferred {
			if account.Name == req.Prefer && available(account, true) {
				return Decision{Account: account.Name, Reason: ReasonResumed}
			}
		}
	}
	if len(candidates) == 0 {
		return Decision{Refusal: refusal(spec, cfg, st, scope, group, now, ScopePool)}
	}
	active := st.Active[group]
	why := ""
	if a, ok := cfg.Find(active); ok {
		if w, hit := st.Account(active).LowWindowFor(spec, a, group, now); hit {
			why = fmt.Sprintf("%s had %d%% of its %s limit for %s left", active, int(w.Fraction*100), strings.ToLower(WindowName(w.Window)), spec.groupLabel(group))
		}
	}
	if candidates[0].Name == active {
		return Decision{Account: active, Reason: ReasonActive}
	}
	return Decision{Account: candidates[0].Name, Reason: ReasonNext, From: active, Why: why}
}

// AutomaticCandidates are the enabled automatic accounts (scope) and those
// of them that can take the group now (not waiting for their stagger slot)
// and were not tried.
func AutomaticCandidates(spec *Spec, cfg Config, st State, group string, tried map[string]bool, now time.Time) (scope, candidates []Account) {
	for _, account := range cfg.Accounts {
		if account.Enabled && account.Automatic {
			scope = append(scope, account)
			if !tried[account.Name] && st.Account(account.Name).AvailableFor(spec, account, group, now, true) && slotHoldUntil(spec, cfg, st, group, account.Name, now, tried).IsZero() {
				candidates = append(candidates, account)
			}
		}
	}
	slices.SortStableFunc(candidates, func(a, b Account) int { d, _ := compareNext(spec, st, group, a, b, now); return d })
	return scope, candidates
}

// Use a planned expiry only for ordering. Slots still use the real week.
func orderingReset(spec *Spec, st State, group string, a Account, now time.Time) (time.Time, bool) {
	state := st.Account(a.Name)
	weekly, known := state.WeeklyReset(spec, group, now)
	if c, ok := state.PlannedCredit(a, now); ok && !c.ExpiresAt.IsZero() && (!known || c.ExpiresAt.Before(weekly)) {
		return c.ExpiresAt, true
	}
	return weekly, known
}

// compareNext supplies both the order and the deciding tie breaker.
func compareNext(spec *Spec, st State, group string, a, b Account, now time.Time) (int, string) {
	ra, knownA := orderingReset(spec, st, group, a, now)
	rb, knownB := orderingReset(spec, st, group, b, now)
	switch {
	case knownA != knownB:
		if knownA {
			return -1, "known reset"
		}
		return 1, "known reset"
	case knownA && !sameReset(ra, rb):
		return ra.Compare(rb), "resets soonest"
	case a.Priority != b.Priority:
		return a.Priority - b.Priority, "higher priority"
	}
	if c := st.Account(a.Name).LastUsedAt.Compare(st.Account(b.Name).LastUsedAt); c != 0 {
		return c, "least recently used"
	}
	return strings.Compare(a.Name, b.Name), "tied by name"
}

// CeilSecond rounds a time up to the second it is shown in.
func CeilSecond(at time.Time) time.Time { return at.Add(time.Second - 1).Truncate(time.Second) }

func sameReset(a, b time.Time) bool {
	gap := a.Sub(b)
	return gap < ResetSameWithin && gap > -ResetSameWithin
}

// NextReset is the soonest reset still ahead that the pool knows for one
// account and group.
func NextReset(resets []Reset, now time.Time) (time.Time, bool) {
	if len(resets) == 0 {
		return time.Time{}, false
	}
	last := resets[len(resets)-1]
	if last.At.After(now) {
		return last.At, true
	}
	if len(resets) < 3 {
		return time.Time{}, false
	}
	period := last.At.Sub(resets[len(resets)-2].At)
	earlier := resets[len(resets)-2].At.Sub(resets[len(resets)-3].At)
	if period <= 0 || (period-earlier).Abs() > max(ResetSameWithin, period/50) || period < last.At.Sub(last.Told) {
		return time.Time{}, false
	}
	periods := now.Sub(last.At)/period + 1
	return last.At.Add(periods * period), true
}

func refuse(kind Kind, message, scope string) Decision {
	return Decision{Refusal: &Refusal{Kind: kind, Message: message, Scope: scope}}
}

func refusal(spec *Spec, cfg Config, st State, accounts []Account, group string, now time.Time, scope string) *Refusal {
	pinned := scope == ScopeAccount
	applyLimits := !pinned
	var spent, signIn, rest []Account
	for _, account := range accounts {
		state := st.Account(account.Name)
		slotHeld := !pinned && !SlotHoldUntil(spec, cfg, st, group, account.Name, now).IsZero()
		switch {
		case state.HeldFor(spec, account, group, now, applyLimits):
			spent = append(spent, account)
		case state.SignInBlocked():
			signIn = append(signIn, account)
		case slotHeld:
			spent = append(spent, account)
		default:
			rest = append(rest, account)
		}
	}
	waiting := 0
	for _, account := range spent {
		if st.Account(account.Name).SignInBlocked() {
			waiting++
		}
	}
	if len(rest) == 0 && waiting == len(spent) && waiting > 0 {
		signIn, spent = append(signIn, spent...), nil
	}
	if len(signIn) == 0 && len(rest) == 0 {
		at, first := FirstBack(spec, cfg, st, group, now)
		message := fmt.Sprintf("every account in the pool is spent for %s", spec.groupLabel(group))
		if pinned {
			message = fmt.Sprintf("account %s is spent for %s", accounts[0].Name, spec.groupLabel(group))
		}
		if at.After(now) {
			message += fmt.Sprintf("; the first back is %s at %s", first, CeilSecond(at).Format(time.RFC3339))
			if !pinned && !SlotHoldUntil(spec, cfg, st, group, first, now).IsZero() {
				message += " (waiting for its slot)"
			}
		} else if first != "" {
			message += fmt.Sprintf("; the pool can resume now on %s", first)
		}
		if a, ok := cfg.Find(first); ok && at.After(now) {
			state := st.Account(first)
			if !state.Groups[group].HeldUntil.After(now) && state.LowForAccount(spec, a, group, now) {
				message += " (" + state.HoldReasonFor(spec, a, group, now, true) + ")"
			}
		}
		return &Refusal{Kind: KindQuota, Message: message, ResetsAt: at, Scope: scope}
	}
	if len(rest) == 0 {
		var steps []string
		for _, account := range signIn {
			step := fmt.Sprintf("`peeragent %s login %s`", spec.CommandName, account.Name)
			if v := st.Account(account.Name).NeedsVerification; v != nil && v.URL != "" {
				step += fmt.Sprintf(" (Google asks to verify %s at %s)", account.Name, v.URL)
			}
			steps = append(steps, step)
		}
		message := fmt.Sprintf("%s account %s needs signing in again: run %s", spec.DisplayName, names(signIn), strings.Join(steps, ", "))
		if len(spent) > 0 {
			message += fmt.Sprintf("; %s spent for %s", names(spent), spec.groupLabel(group))
		}
		return &Refusal{Kind: KindSignIn, Message: message, Scope: scope}
	}
	var until time.Time
	var cooling []string
	for _, account := range rest {
		state := st.Account(account.Name)
		if state.Cooling(now) {
			cooling = append(cooling, account.Name)
			if until.IsZero() || state.CooldownUntil.Before(until) {
				until = state.CooldownUntil
			}
		}
	}
	message := fmt.Sprintf("the accounts with room for %s were already tried in this job (%s); start it again", spec.groupLabel(group), names(rest))
	if len(cooling) > 0 {
		message = fmt.Sprintf("%s is turning away %s for a while, until %s", spec.DisplayName, strings.Join(cooling, ", "), CeilSecond(until).Format(time.RFC3339))
	}
	if len(signIn) > 0 {
		message += fmt.Sprintf("; %s needs signing in (`peeragent %s login %s`)", names(signIn), spec.CommandName, signIn[0].Name)
	}
	return &Refusal{Kind: KindBusy, Message: message, ResetsAt: until, Scope: scope}
}

// PoolReturn combines the independent accounts for one provider and group.
// A zero deadline means ready now. An empty result means no eligible account.
type PoolReturn struct {
	At      time.Time
	Account string
}

func (r *PoolReturn) Include(name string, until, now time.Time) {
	if until.Before(now) {
		until = now
	}
	if r.Account == "" || until.Before(r.At) {
		r.At, r.Account = until.UTC(), name
	}
}

// FirstBack reports when automatic placement can resume, even if a particular
// session is pinned or has already tried an otherwise available account.
func FirstBack(spec *Spec, cfg Config, st State, group string, now time.Time) (time.Time, string) {
	var plan SlotPlan
	if !spec.SoftSlots && spec.quotaReadable() {
		plan = PlanGroup(spec, cfg, st, group, now)
	}
	var result PoolReturn
	for _, account := range cfg.Accounts {
		state := st.Account(account.Name)
		if !account.Enabled || !account.Automatic || state.SignInBlocked() {
			continue
		}
		back := state.HoldUntilFor(spec, account, group, now, true)
		if _, marked := state.PlannedCredit(account, now); marked && state.LowForAccount(spec, account, group, now) {
			back = now
		}
		if !spec.SoftSlots {
			if slot := SlotHoldUntil(spec, cfg, st, group, account.Name, now); slot.After(back) {
				back = slot
			}
			if _, weekEnd, running := state.WeeklyStart(spec, group, now); running && !back.Before(weekEnd) {
				if s, ok := plan.SlotFor(account.Name); ok && s.NextSlot.After(back) {
					back = s.NextSlot
				}
			}
		}
		if state.CooldownUntil.After(back) {
			back = state.CooldownUntil
		}
		result.Include(account.Name, back, now)
	}
	return result.At, result.Account
}

func names(accounts []Account) string {
	var out []string
	for _, account := range accounts {
		out = append(out, account.Name)
	}
	return strings.Join(out, ", ")
}

// Take applies a decision: a move to the next account makes it the group's
// active account, and the account chosen is marked used.
func Take(spec *Spec, st State, model string, decision Decision, job string, now time.Time) (State, []Event) {
	if decision.Account == "" {
		return st, nil
	}
	st = st.Clone()
	group := spec.groupOf(model)
	account := st.Account(decision.Account)
	account.LastUsedAt = now
	st.Accounts[decision.Account] = account
	var events []Event
	if decision.Reason == ReasonNext {
		st.Active[group] = decision.Account
		events = append(events, Event{At: now, Kind: EventActive, Account: decision.Account, From: decision.From, Group: group, Model: model, Job: job, Text: decision.Why})
	}
	return st, events
}
