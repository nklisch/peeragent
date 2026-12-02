package agypool

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/nklisch/peeragent/internal/gemini"
)

// Request is one attempt asking for an account.
type Request struct {
	Model string
	Tried []string
	// Prefer is taken first while it is a candidate (a resumed session's
	// account); Only pins the attempt to one account.
	Prefer string
	Only   string
}

// How a decision was reached.
const (
	ReasonActive  = "active"  // the group's active account
	ReasonNext    = "next"    // the group moved to the next account
	ReasonResumed = "resumed" // the resumed session's own account
	ReasonPinned  = "pinned"  // --account
)

// Decision is the account an attempt takes, or the pool's refusal.
type Decision struct {
	Account string
	Reason  string
	// From is the group's active account before a move to the next.
	From string
	// Why says why the group moved, when the reason is the active account's
	// quota running low.
	Why     string
	Refusal *gemini.Refusal
}

// Choose picks the account for an attempt on req.Model.
//
// Candidates are enabled, automatic, signed in, not cooling, not holding the
// model's quota group (a stop's hold, or a fresh reading of none left), not
// waiting for their stagger slot, and not yet tried by this job; a limit read
// empty (weekly or 5-hour) holds the account until that limit refills. A
// resumed session's account is taken first while it has any room (low or
// waiting for its slot). Otherwise, while some candidate has room, one whose
// fresh reading of either limit is below the low threshold is passed over, so
// a group steps around it before it runs dry. Of the rest, the first in
// compareNext's order takes the job and is the group's active account: the one
// whose weekly limit resets soonest. Its order is stable, so every job of the
// group stays on one account, for the prompt cache, until a limit steps around
// it, and returns to it when that limit refills. A pinned attempt takes only
// its account, automatic or not, ignoring stagger holds.
func Choose(cfg Config, st State, req Request, now time.Time) Decision {
	group := gemini.QuotaGroup(req.Model)
	tried := map[string]bool{}
	for _, name := range req.Tried {
		tried[name] = true
	}
	available := func(account Account) bool {
		return !tried[account.Name] && st.account(account.Name).available(group, now)
	}
	if req.Only != "" {
		account, ok := cfg.find(req.Only)
		switch {
		case !ok:
			return refuse(gemini.KindFailed, fmt.Sprintf("the account pool has no account named %s; `peeragent agy-pool status` lists them", req.Only), gemini.ScopeAccount)
		case !account.Enabled:
			return refuse(gemini.KindFailed, fmt.Sprintf("account %s is disabled; enable it with `peeragent agy-pool enable %s`", req.Only, req.Only), gemini.ScopeAccount)
		case available(account):
			return Decision{Account: account.Name, Reason: ReasonPinned}
		}
		return Decision{Refusal: refusal(cfg, st, []Account{account}, group, now, gemini.ScopeAccount)}
	}

	scope, candidates := automaticCandidates(cfg, st, group, tried, now)
	if len(scope) == 0 {
		return refuse(gemini.KindFailed, "the account pool has no enabled automatic account; enable one with `peeragent agy-pool enable NAME`, or pin a job with --account NAME", gemini.ScopePool)
	}
	// A resumed session keeps its own account while it has any room (even while
	// waiting for its stagger slot): moving it would start a fresh conversation
	// and lose the saved one.
	if req.Prefer != "" {
		for _, account := range scope {
			if account.Name == req.Prefer && available(account) {
				return Decision{Account: account.Name, Reason: ReasonResumed}
			}
		}
	}
	if len(candidates) == 0 {
		return Decision{Refusal: refusal(cfg, st, scope, group, now, gemini.ScopePool)}
	}
	active := st.Active[group]
	var roomy []Account
	for _, account := range candidates {
		if !st.account(account.Name).low(group, now) {
			roomy = append(roomy, account)
		}
	}
	why := ""
	if len(roomy) > 0 {
		if active != "" && st.account(active).low(group, now) && slices.ContainsFunc(candidates, func(a Account) bool { return a.Name == active }) {
			q, _ := st.account(active).reading(group, now)
			w, _ := q.Lowest(now)
			why = fmt.Sprintf("%s had %d%% of its %s limit for %s left", active, int(w.Fraction*100), strings.ToLower(WindowName(w.Window)), GroupLabel(group))
		}
		candidates = roomy
	}
	slices.SortStableFunc(candidates, func(a, b Account) int { return compareNext(st, group, a, b, now) })
	if candidates[0].Name == active {
		return Decision{Account: active, Reason: ReasonActive}
	}
	return Decision{Account: candidates[0].Name, Reason: ReasonNext, From: active, Why: why}
}

// automaticCandidates are the enabled automatic accounts (scope) and those
// of them that can take the group now (not waiting for their stagger slot)
// and were not tried.
func automaticCandidates(cfg Config, st State, group string, tried map[string]bool, now time.Time) (scope, candidates []Account) {
	for _, account := range cfg.Accounts {
		if account.Enabled && account.Automatic {
			scope = append(scope, account)
			if !tried[account.Name] && st.account(account.Name).available(group, now) && slotHoldUntil(cfg, st, group, account.Name, now).IsZero() {
				candidates = append(candidates, account)
			}
		}
	}
	return scope, candidates
}

func (a AccountState) available(group string, now time.Time) bool {
	return !a.signInBlocked() && !a.cooling(now) && !a.held(group, now)
}

// compareNext orders a group's accounts: the account whose weekly limit
// resets soonest first, so a week's quota is used before it is lost; an
// account whose weekly reset is unknown (never read, or its week unused, when
// agy's reset is only a week from now) after every known one; then priority,
// then least recently used, then name. Resets within resetSameWithin are one
// moment. The 5-hour limit never orders: it only steps around an account
// (Choose).
func compareNext(st State, group string, a, b Account, now time.Time) int {
	ra, knownA := st.account(a.Name).weeklyReset(group, now)
	rb, knownB := st.account(b.Name).weeklyReset(group, now)
	switch {
	case knownA != knownB:
		if knownA {
			return -1
		}
		return 1
	case knownA && !sameReset(ra, rb):
		return ra.Compare(rb)
	case a.Priority != b.Priority:
		return a.Priority - b.Priority
	}
	if c := st.account(a.Name).LastUsedAt.Compare(st.account(b.Name).LastUsedAt); c != 0 {
		return c
	}
	return strings.Compare(a.Name, b.Name)
}

// weeklyReset is when the group's weekly limit on the account refills, from
// agy's latest reading of it, stale or not (a reading too old to hold still
// orders): known while that week is in use and its reset is ahead.
func (a AccountState) weeklyReset(group string, now time.Time) (time.Time, bool) {
	q := a.Groups[group].Quota
	if q == nil || !QuotaReadable() {
		return time.Time{}, false
	}
	for _, w := range q.live(now) {
		if w.Window == "weekly" && w.Fraction < 1 && w.ResetAt.After(now) {
			return w.ResetAt, true
		}
	}
	return time.Time{}, false
}

// ceilSecond rounds a time up to the second it is shown in: a caller waking
// at the time a refusal names finds the hold gone.
func ceilSecond(at time.Time) time.Time { return at.Add(time.Second - 1).Truncate(time.Second) }

func sameReset(a, b time.Time) bool {
	gap := a.Sub(b)
	return gap < resetSameWithin && gap > -resetSameWithin
}

// NextReset is the soonest reset still ahead that the pool knows for one
// account and group. A told reset ahead of now is known. Once it has passed,
// the next is carried forward by the window's period only when the last three
// resets show one: two equal gaps, each at least as long as the last reset was
// told ahead (a reset lies within one period of the moment it is told), equal
// to within resetSameWithin or a fiftieth of the period. Two
// dates show no period: they may lie cycles apart, or in different windows.
// Anything less leaves the next reset unknown.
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
	if period <= 0 || (period-earlier).Abs() > max(resetSameWithin, period/50) || period < last.At.Sub(last.Told) {
		return time.Time{}, false
	}
	periods := now.Sub(last.At)/period + 1
	return last.At.Add(periods * period), true
}

func refuse(kind gemini.Kind, message, scope string) Decision {
	return Decision{Refusal: &gemini.Refusal{Kind: kind, Message: message, Scope: scope}}
}

// refusal says why none of accounts can take the group: every one is spent
// or waiting for its stagger slot (usage limited, until the first returns); or
// every one not spent needs signing in (auth required); or what stands in the
// way is cooldowns, or that this job already tried them (capacity).
func refusal(cfg Config, st State, accounts []Account, group string, now time.Time, scope string) *gemini.Refusal {
	pinned := scope == gemini.ScopeAccount
	var spent, signIn, rest []Account
	for _, account := range accounts {
		state := st.account(account.Name)
		slotHeld := !pinned && !slotHoldUntil(cfg, st, group, account.Name, now).IsZero()
		switch {
		case state.held(group, now):
			spent = append(spent, account)
		case state.signInBlocked():
			signIn = append(signIn, account)
		case slotHeld:
			spent = append(spent, account)
		default:
			rest = append(rest, account)
		}
	}
	// A held account that also needs signing in does not come back with time
	// alone: when every held account does, the pool needs a sign-in.
	waiting := 0
	for _, account := range spent {
		if st.account(account.Name).signInBlocked() {
			waiting++
		}
	}
	if len(rest) == 0 && waiting == len(spent) && waiting > 0 {
		signIn, spent = append(signIn, spent...), nil
	}
	if len(signIn) == 0 && len(rest) == 0 {
		at, first := firstBack(cfg, st, spent, group, now, !pinned)
		message := fmt.Sprintf("every account in the pool is spent for %s; the first back is %s at %s", GroupLabel(group), first, ceilSecond(at).Format(time.RFC3339))
		if pinned {
			message = fmt.Sprintf("account %s is spent for %s until %s", first, GroupLabel(group), ceilSecond(at).Format(time.RFC3339))
		}
		if stop := st.account(first).holdReason(group, now); stop != "" {
			message += " (" + stop + ")"
		} else if !pinned && !slotHoldUntil(cfg, st, group, first, now).IsZero() {
			message += " (waiting for its slot until " + ceilSecond(at).Format(time.RFC3339) + ")"
		}
		return &gemini.Refusal{Kind: gemini.KindQuota, Message: message, ResetsAt: at, Scope: scope}
	}
	if len(rest) == 0 {
		var steps []string
		for _, account := range signIn {
			step := fmt.Sprintf("`peeragent agy-pool login %s`", account.Name)
			if v := st.account(account.Name).NeedsVerification; v != nil && v.URL != "" {
				step += fmt.Sprintf(" (Google asks to verify %s at %s)", account.Name, v.URL)
			}
			steps = append(steps, step)
		}
		message := fmt.Sprintf("Antigravity account %s needs signing in again: run %s", names(signIn), strings.Join(steps, ", "))
		if len(spent) > 0 {
			message += fmt.Sprintf("; %s spent for %s", names(spent), GroupLabel(group))
		}
		return &gemini.Refusal{Kind: gemini.KindSignIn, Message: message, Scope: scope}
	}
	var until time.Time
	var cooling []string
	for _, account := range rest {
		state := st.account(account.Name)
		if state.cooling(now) {
			cooling = append(cooling, account.Name)
			if until.IsZero() || state.CooldownUntil.Before(until) {
				until = state.CooldownUntil
			}
		}
	}
	message := fmt.Sprintf("the accounts with room for %s were already tried in this job (%s); start it again", GroupLabel(group), names(rest))
	if len(cooling) > 0 {
		message = fmt.Sprintf("Antigravity is turning away %s for a while, until %s", strings.Join(cooling, ", "), ceilSecond(until).Format(time.RFC3339))
	}
	if len(signIn) > 0 {
		message += fmt.Sprintf("; %s needs signing in (`peeragent agy-pool login %s`)", names(signIn), signIn[0].Name)
	}
	return &gemini.Refusal{Kind: gemini.KindBusy, Message: message, ResetsAt: until, Scope: scope}
}

// firstBack is the earliest time an account takes the group again: the later
// of its hold, its stagger slot (when countSlots is true), and its cooldown,
// minimised over the accounts. Accounts that also need signing in count only
// when every one does.
func firstBack(cfg Config, st State, accounts []Account, group string, now time.Time, countSlots bool) (time.Time, string) {
	var plan SlotPlan
	if countSlots && QuotaReadable() {
		plan = PlanGroup(cfg, st, group, now)
	}
	var at time.Time
	var first string
	for _, wantSignedIn := range []bool{true, false} {
		for _, account := range accounts {
			state := st.account(account.Name)
			if wantSignedIn && state.signInBlocked() {
				continue
			}
			back := state.holdUntil(group, now)
			if countSlots {
				if slot := slotHoldUntil(cfg, st, group, account.Name, now); slot.After(back) {
					back = slot
				}
				// If a running week is held all the way to its end (e.g. its
				// weekly limit is empty), the account still waits for its next
				// slot once that week ends.
				if _, weekEnd, running := state.weeklyStart(group, now); running && !back.IsZero() && !back.Before(weekEnd) {
					if s, ok := plan.slotFor(account.Name); ok && s.NextSlot.After(back) {
						back = s.NextSlot
					}
				}
			}
			if state.CooldownUntil.After(back) {
				back = state.CooldownUntil
			}
			if first == "" || back.Before(at) {
				at, first = back, account.Name
			}
		}
		if first != "" {
			break
		}
	}
	return at.UTC(), first
}

func names(accounts []Account) string {
	var out []string
	for _, account := range accounts {
		out = append(out, account.Name)
	}
	return strings.Join(out, ", ")
}

// Take applies a decision: a move to the next account makes it the group's
// active account, and the account chosen is marked used. Pinned and resumed
// attempts leave the group's active account where it is.
func Take(st State, model string, decision Decision, job string, now time.Time) (State, []Event) {
	if decision.Account == "" {
		return st, nil
	}
	st = st.clone()
	group := gemini.QuotaGroup(model)
	account := st.account(decision.Account)
	account.LastUsedAt = now
	st.Accounts[decision.Account] = account
	var events []Event
	if decision.Reason == ReasonNext {
		st.Active[group] = decision.Account
		events = append(events, Event{At: now, Kind: EventActive, Account: decision.Account, From: decision.From, Group: group, Model: model, Job: job, Text: decision.Why})
	}
	return st, events
}
