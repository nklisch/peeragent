package accountpool

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"math"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Where a quota reading came from.
const (
	QuotaFromJob   = "job"
	QuotaFromProbe = "probe"
)

// RefusalLag is how long after a refusal a reading showing room must wait
// before it counts toward lifting the hold, guarding against lagging usage
// reports immediately after a refusal.
const RefusalLag = 5 * time.Minute

// RefusalConfirmReads is how many confirming readings (spaced by at least
// RefusalConfirmGap) past RefusalLag are needed to lift a refusal hold early.
const RefusalConfirmReads = 2

// RefusalConfirmGap is the minimum span between the first and confirming free
// readings past RefusalLag.
const RefusalConfirmGap = time.Minute

// RefusalOld is how old a refusal must be before a single reading showing room
// lifts the hold immediately. An unknown refusal time (for example from an
// older binary writing state.json without held_at) also counts as old.
const RefusalOld = 30 * time.Minute

// SlidingMargin is the tolerance used to distinguish an unstarted rolling
// window (whose reset sits at readAt + window length) from a fixed reset clock.
const SlidingMargin = 2 * time.Minute

// WindowLength returns the nominal length of a quota window, or 0 if unknown.
func WindowLength(window string) time.Duration {
	switch window {
	case "5h":
		return 5 * time.Hour
	case "daily":
		return 24 * time.Hour
	case "weekly", "fable", "opus", "sonnet", "haiku", "apps":
		return WeekLength
	}
	return 0
}

// HasFixedReset reports whether w has a fixed reset clock already ticking
// (as opposed to an unstarted rolling window whose reset slides with readAt).
func (w Window) HasFixedReset(readAt time.Time) bool {
	if w.ResetAt.IsZero() {
		return false
	}
	if w.Fraction < 1 {
		return true
	}
	if !w.ReadAt.IsZero() {
		readAt = w.ReadAt
	}
	if readAt.IsZero() {
		return false
	}
	length := WindowLength(w.Window)
	if length <= 0 {
		return false
	}
	return w.ResetAt.Sub(readAt) < length-SlidingMargin
}

// HasRoom reports whether q has at least one live window at at and every live
// window has room (> 0 remaining).
func HasRoom(q *Quota, at time.Time) bool {
	if q == nil {
		return false
	}
	live := q.Live(at)
	if len(live) == 0 {
		return false
	}
	for _, w := range live {
		if w.Fraction <= 0 {
			return false
		}
	}
	return true
}

// ApplyFreeReading updates a refusal hold from a strictly newer reading at at.
// A reading showing room in every applicable window lifts the hold immediately
// once the refusal is at least RefusalOld old (or its time is unknown, as when
// an older binary strips held_at). For fresher refusals it waits past
// RefusalLag and requires RefusalConfirmReads readings spaced by at least
// RefusalConfirmGap. Any reading without room resets the confirmation count.
func ApplyFreeReading(state GroupState, at time.Time, hasRoom bool) GroupState {
	if !at.Before(state.HeldUntil) {
		return state
	}
	if !state.HeldAt.IsZero() && !at.After(state.HeldAt) {
		return state
	}
	if !hasRoom {
		state.FreeSince, state.FreeReads = time.Time{}, 0
		return state
	}
	if state.HeldAt.IsZero() || at.Sub(state.HeldAt) >= RefusalOld {
		state.HeldAt, state.HeldUntil = time.Time{}, time.Time{}
		state.FreeSince, state.FreeReads = time.Time{}, 0
		state.Stop, state.Model = "", ""
		return state
	}
	if at.Sub(state.HeldAt) < RefusalLag {
		return state
	}
	if state.FreeReads == 0 {
		state.FreeSince = at.UTC()
		state.FreeReads = 1
		return state
	}
	if at.Sub(state.FreeSince) < RefusalConfirmGap {
		return state
	}
	state.FreeReads++
	if state.FreeReads >= RefusalConfirmReads {
		state.HeldAt, state.HeldUntil = time.Time{}, time.Time{}
		state.FreeSince, state.FreeReads = time.Time{}, 0
		state.Stop, state.Model = "", ""
	}
	return state
}

// WindowRank defines canonical display order: 5-hour first, then weekly, then
// any model-specific or other windows.
func WindowRank(window string) int {
	switch window {
	case "5h":
		return 0
	case "weekly":
		return 1
	case "fable":
		return 2
	case "opus":
		return 3
	case "sonnet":
		return 4
	case "haiku":
		return 5
	case "apps":
		return 6
	case "daily":
		return 7
	default:
		return 8
	}
}

// SortWindows returns a copy of windows in canonical display order (5h, weekly, ...).
func SortWindows(windows []Window) []Window {
	out := slices.Clone(windows)
	slices.SortStableFunc(out, func(a, b Window) int {
		if d := WindowRank(a.Window) - WindowRank(b.Window); d != 0 {
			return d
		}
		return strings.Compare(a.Window, b.Window)
	})
	return out
}

// Quota is one quota group's reading on one account: each of the group's
// limits (weekly, 5-hour, etc.), as the provider reported it.
type Quota struct {
	Windows []Window  `json:"windows"`
	ReadAt  time.Time `json:"read_at"`
	Source  string    `json:"source"`
}

// Window is one limit of a quota group.
type Window struct {
	// ReadAt distinguishes partial provider updates from a full reading.
	ReadAt   time.Time `json:"read_at,omitzero"`
	ID       string    `json:"id"`
	Window   string    `json:"window"`
	Fraction float64   `json:"fraction"`
	Amount   *int64    `json:"amount,omitempty"`
	ResetAt  time.Time `json:"reset_at,omitzero"`
}

// ResetOptions holds provider-reported usage reset credits and balance credits.
type ResetOptions struct {
	AvailableResets int           `json:"available_resets,omitempty"`
	ResetCredits    []ResetCredit `json:"reset_credits,omitempty"`
	Credits         *CreditsInfo  `json:"credits,omitempty"`
	PlanType        string        `json:"plan_type,omitempty"`
}

// ResetCredit is one earned/free rate-limit reset credit reported by Codex.
type ResetCredit struct {
	ID          string    `json:"id"`
	Title       string    `json:"title,omitempty"`
	Description string    `json:"description,omitempty"`
	Status      string    `json:"status,omitempty"`
	GrantedAt   time.Time `json:"granted_at,omitzero"`
	ExpiresAt   time.Time `json:"expires_at,omitzero"`
}

// AvailableCredits excludes expired offers even between provider reads.
func (a AccountState) AvailableCredits(now time.Time) []ResetCredit {
	var credits []ResetCredit
	if a.ResetOptions != nil && a.ResetOptions.AvailableResets > 0 {
		for _, c := range a.ResetOptions.ResetCredits {
			if c.ID != "" && strings.TrimSpace(c.ID) == c.ID && (c.Status == "" || c.Status == "available") && (c.ExpiresAt.IsZero() || now.Before(c.ExpiresAt)) {
				credits = append(credits, c)
			}
		}
	}
	return credits
}

// PlannedCredit is the earliest expiring eligible mark. An undated credit
// can be used at the stop but cannot bring a weekly reset forward.
func (a AccountState) PlannedCredit(account Account, now time.Time) (ResetCredit, bool) {
	var first ResetCredit
	if len(account.PlannedResets) > 0 {
		for _, c := range a.AvailableCredits(now) {
			if !account.PlannedResets[c.ID] {
				continue
			}
			if first.ID == "" || !c.ExpiresAt.IsZero() && (first.ExpiresAt.IsZero() || c.ExpiresAt.Before(first.ExpiresAt)) {
				first = c
			}
		}
	}
	return first, first.ID != ""
}

// CreditsInfo is the account's credit balance reported by Codex.
type CreditsInfo struct {
	HasCredits bool   `json:"has_credits"`
	Unlimited  bool   `json:"unlimited,omitempty"`
	Balance    string `json:"balance,omitempty"`
}

// Clone returns a deep copy of ResetOptions.
func (r *ResetOptions) Clone() *ResetOptions {
	if r == nil {
		return nil
	}
	cp := *r
	cp.ResetCredits = slices.Clone(r.ResetCredits)
	if r.Credits != nil {
		c := *r.Credits
		cp.Credits = &c
	}
	return &cp
}

// Live are the windows a reading still says something about at now: those
// whose reset has not passed. A window that has reset is full again.
func (q Quota) Live(now time.Time) []Window {
	var out []Window
	for _, w := range q.Windows {
		if w.ResetAt.IsZero() || now.Before(w.ResetAt) {
			out = append(out, w)
		}
	}
	return out
}

// Lowest is the live window with the least left: the one that binds.
func (q Quota) Lowest(now time.Time) (Window, bool) {
	var low Window
	found := false
	for _, w := range q.Live(now) {
		if !found || w.Fraction < low.Fraction {
			low, found = w, true
		}
	}
	return low, found
}

// GroupQuota is one quota group as one reading saw it.
type GroupQuota struct {
	Windows []Window
}

// Readings are one provider quota reading across groups.
type Readings struct {
	Groups       map[string]GroupQuota
	Unknown      []string
	Banked       int
	ResetOptions *ResetOptions
	At           time.Time
}

// ApplyQuota keeps a reading of account name, stamped with when it was read
// (readings.At, else now).
func ApplyQuota(spec *Spec, st State, name string, readings Readings, source string, now time.Time) State {
	at := readings.At
	if at.IsZero() {
		at = now
	}
	at = at.UTC()
	st = st.Clone()
	account := st.Account(name)
	newest := false
	for _, group := range spec.Groups {
		reading, ok := readings.Groups[group]
		if !ok {
			continue
		}
		state := account.Groups[group]
		if state.NewestRead.After(at) || state.Quota != nil && state.Quota.ReadAt.After(at) {
			continue
		}
		var prevReadAt time.Time
		if state.Quota != nil {
			prevReadAt = state.Quota.ReadAt
		}
		newest = true
		state.NewestRead = at
		q := &Quota{Windows: slices.Clone(reading.Windows), ReadAt: at, Source: source}
		state.Quota = q
		if low, ok := q.Lowest(at); ok && low.Fraction < 1 && low.ResetAt.After(at) {
			state.Resets = AddReset(state.Resets, Reset{At: low.ResetAt, Told: at})
		}
		if state.Prime != nil && (state.Prime.Failures > 0 || state.Prime.Error != "") {
			for _, w := range q.Live(at) {
				if w.Window == "weekly" && w.HasFixedReset(at) && w.ResetAt.After(at) {
					state.Prime.Failures, state.Prime.FailedAt, state.Prime.Error = 0, time.Time{}, ""
					if state.Prime.Empty() {
						state.Prime = nil
					}
					break
				}
			}
		}
		if spec.Provider != "claude" && (prevReadAt.IsZero() || at.After(prevReadAt)) {
			state = ApplyFreeReading(state, at, HasRoom(q, at))
		}
		account.Groups[group] = state
	}
	if newest {
		account.BankedResets = readings.Banked
		account.UsageRetryAt, account.UsageRetryStreak = time.Time{}, 0
		if readings.ResetOptions != nil {
			account.ResetOptions = readings.ResetOptions.Clone()
		}
	} else if readings.ResetOptions != nil && account.ResetOptions == nil {
		account.ResetOptions = readings.ResetOptions.Clone()
	}
	st.Accounts[name] = account
	return st
}

// Reading is the group's reading while it counts: fresh, with a window that
// has not reset since, and on a host that reads quota.
func (a AccountState) Reading(spec *Spec, group string, now time.Time) (Quota, bool) {
	q := a.Groups[group].Quota
	if q == nil || !spec.quotaReadable() || now.Sub(q.ReadAt) > spec.limits().Fresh || len(q.Live(now)) == 0 {
		return Quota{}, false
	}
	return *q, true
}

// DryUntil is when a group a fresh reading found empty has room again: the
// latest reset among its empty windows; zero when none is empty.
func (a AccountState) DryUntil(spec *Spec, group string, now time.Time) time.Time {
	return a.DryUntilFor(spec, Account{}, group, now, false)
}

// DryUntilFor is when a group found empty or (when applyLimits is true) at or
// above the account's usage limit has room again. A window read at zero with a
// stated reset date stays spent until that reset date passes or a newer reading
// shows room, however old the reading is; undated empties and soft stop limits
// apply only while the reading is fresh.
func (a AccountState) DryUntilFor(spec *Spec, account Account, group string, now time.Time, applyLimits bool) time.Time {
	q := a.Groups[group].Quota
	if q == nil || !spec.quotaReadable() {
		return time.Time{}
	}
	fresh := now.Sub(q.ReadAt) <= spec.limits().Fresh
	res := ResolveThresholds(spec, account)
	var until time.Time
	for _, w := range q.Live(now) {
		if w.Fraction <= 0 && !w.ResetAt.IsZero() {
			if w.ResetAt.After(until) {
				until = w.ResetAt
			}
			continue
		}
		if !fresh {
			continue
		}
		floor := 0.0
		if applyLimits {
			floor = limitFloor(res, w)
		}
		if (floor == 0 && w.Fraction <= 0) || (floor > 0 && w.Fraction <= floor+1e-9) {
			reset := w.ResetAt
			if reset.IsZero() {
				reset = q.ReadAt.Add(spec.limits().Fresh)
			}
			if reset.After(until) {
				until = reset
			}
		}
	}
	return until
}

func limitFloor(res ResolvedThresholds, w Window) float64 {
	if w.Window == "weekly" {
		return float64(100-res.StopWeekly) / 100.0
	}
	return float64(100-res.Stop5h) / 100.0
}

// Low says a fresh reading found one of the group's live limits below its
// threshold.
func (a AccountState) Low(spec *Spec, group string, now time.Time) bool {
	_, ok := a.LowWindow(spec, group, now)
	return ok
}

// LowForAccount says a fresh reading found one of the group's live limits at
// or past account's stop threshold.
func (a AccountState) LowForAccount(spec *Spec, account Account, group string, now time.Time) bool {
	_, ok := a.LowWindowFor(spec, account, group, now)
	return ok
}

// LowWindow is the live limit of a fresh reading below its threshold, the
// emptiest where several are.
func (a AccountState) LowWindow(spec *Spec, group string, now time.Time) (Window, bool) {
	return a.LowWindowFor(spec, Account{}, group, now)
}

// LowWindowFor is the live limit at or past account's stop threshold, the
// emptiest where several are. A zero window with a stated reset date counts
// even when the reading is stale.
func (a AccountState) LowWindowFor(spec *Spec, account Account, group string, now time.Time) (Window, bool) {
	q := a.Groups[group].Quota
	if q == nil || !spec.quotaReadable() {
		return Window{}, false
	}
	fresh := now.Sub(q.ReadAt) <= spec.limits().Fresh
	res := ResolveThresholds(spec, account)
	var found Window
	seen := false
	for _, w := range q.Live(now) {
		hit := (w.Fraction <= 0 && !w.ResetAt.IsZero()) || (fresh && w.Fraction <= limitFloor(res, w)+1e-9)
		if hit && (!seen || w.Fraction < found.Fraction) {
			found, seen = w, true
		}
	}
	return found, seen
}

// NotStarted is what a full limit says in place of its reset.
const NotStarted = "not started: begins at first use"

// WindowName is a window's length for people: Weekly, 5-hour, Daily.
func WindowName(window string) string {
	switch window {
	case "weekly":
		return "Weekly"
	case "5h":
		return "5-hour"
	case "daily":
		return "Daily"
	}
	return window
}

// HoldUntil is when the group takes jobs again: the later of a stop's hold
// and an empty fresh reading's reset; zero when neither holds it.
func (a AccountState) HoldUntil(spec *Spec, group string, now time.Time) time.Time {
	return a.HoldUntilFor(spec, Account{}, group, now, false)
}

// HoldUntilFor is when the group takes jobs again, optionally counting the
// account's usage limits.
func (a AccountState) HoldUntilFor(spec *Spec, account Account, group string, now time.Time, applyLimits bool) time.Time {
	var until time.Time
	if held := a.Groups[group].HeldUntil; now.Before(held) {
		until = held
	}
	if dry := a.DryUntilFor(spec, account, group, now, applyLimits); dry.After(until) {
		until = dry
	}
	return until
}

// HoldReason is what holds the group, in words.
func (a AccountState) HoldReason(spec *Spec, group string, now time.Time) string {
	return a.HoldReasonFor(spec, Account{}, group, now, false)
}

// HoldReasonFor is what holds the group, in words, including usage limits.
func (a AccountState) HoldReasonFor(spec *Spec, account Account, group string, now time.Time, applyLimits bool) string {
	state := a.Groups[group]
	if now.Before(state.HeldUntil) && state.Stop != "" {
		return state.Stop
	}
	if !a.DryUntilFor(spec, account, group, now, applyLimits).IsZero() {
		q := a.Groups[group].Quota
		if q != nil && spec.quotaReadable() {
			fresh := now.Sub(q.ReadAt) <= spec.limits().Fresh
			res := ResolveThresholds(spec, account)
			var spent []string
			var limited []string
			for _, w := range q.Live(now) {
				if w.Fraction <= 0 && (!w.ResetAt.IsZero() || fresh) {
					spent = append(spent, strings.ToLower(WindowName(w.Window)))
					continue
				}
				if fresh && applyLimits {
					floor := limitFloor(res, w)
					if floor > 0 && w.Fraction <= floor+1e-9 {
						pct := res.Stop5h
						if w.Window == "weekly" {
							pct = res.StopWeekly
						}
						limited = append(limited, fmt.Sprintf("%s usage reached its %d%% limit", strings.ToLower(WindowName(w.Window)), pct))
					}
				}
			}
			if len(spent) > 0 {
				return spec.sourceName() + " reports the " + strings.Join(spent, " and ") + " limit used up"
			}
			if len(limited) > 0 {
				return strings.Join(limited, "; ")
			}
		}
	}
	return state.Stop
}

// LacksReading says some of groups has no reading that counts.
func (a AccountState) LacksReading(spec *Spec, groups []string, now time.Time) bool {
	for _, group := range groups {
		if _, ok := a.Reading(spec, group, now); !ok {
			return true
		}
	}
	return false
}

// Probing is when the probe in flight on the account ends at the latest;
// zero when none is.
func (a AccountState) Probing(now time.Time) time.Time {
	if now.Before(a.QuotaProbing) {
		return a.QuotaProbing
	}
	return time.Time{}
}

// Available says the account can run jobs for group at now.
func (a AccountState) Available(spec *Spec, group string, now time.Time) bool {
	return !a.SignInBlocked() && !a.Cooling(now) && !a.Held(spec, group, now)
}

// AvailableFor says the account can run jobs for group at now, optionally
// respecting its configured usage limits.
func (a AccountState) AvailableFor(spec *Spec, account Account, group string, now time.Time, applyLimits bool) bool {
	return !a.SignInBlocked() && !a.Cooling(now) && !a.HeldFor(spec, account, group, now, applyLimits)
}

// RefusalHeld reports whether group is held by a provider refusal while its
// current live reading shows room in every window (within stop limits too).
func (a AccountState) RefusalHeld(spec *Spec, account Account, group string, now time.Time) (held bool, heldAt, freeSince time.Time) {
	state := a.Groups[group]
	if !now.Before(state.HeldUntil) {
		return false, time.Time{}, time.Time{}
	}
	if !a.DryUntilFor(spec, account, group, now, true).IsZero() {
		return false, time.Time{}, time.Time{}
	}
	q := state.Quota
	if q == nil || !spec.quotaReadable() || !HasRoom(q, now) {
		return false, time.Time{}, time.Time{}
	}
	freeSince = state.FreeSince
	if freeSince.IsZero() && (state.HeldAt.IsZero() || q.ReadAt.After(state.HeldAt)) {
		freeSince = q.ReadAt
	}
	return true, state.HeldAt, freeSince
}

// WeeklyReset is when the group's weekly limit on the account refills, from
// the latest reading of it, stale or not. A week with a fixed end and quota
// left counts as started whatever its percentage.
func (a AccountState) WeeklyReset(spec *Spec, group string, now time.Time) (time.Time, bool) {
	q := a.Groups[group].Quota
	if q == nil || !spec.quotaReadable() {
		return time.Time{}, false
	}
	for _, w := range q.Live(now) {
		if w.Window == "weekly" && w.HasFixedReset(q.ReadAt) && w.ResetAt.After(now) {
			return w.ResetAt, true
		}
	}
	return time.Time{}, false
}

// ClaimJobRead takes the turn to ask a running job for quota, at most once per
// JobEvery per account across every job.
func ClaimJobRead(spec *Spec, st State, name string, now time.Time) (State, bool) {
	account := st.Account(name)
	if !account.QuotaAskedAt.IsZero() && now.Sub(account.QuotaAskedAt) < spec.limits().JobEvery {
		return st, false
	}
	st = st.Clone()
	account = st.Account(name)
	account.QuotaAskedAt = now
	st.Accounts[name] = account
	return st, true
}

// Reservation identifies one active per-account lease under pool.lock.
// Passing the reservation back to release or apply prevents an expired holder
// from clearing or overwriting a newer owner's lease.
type Reservation struct {
	Account string
	Until   time.Time
	Owner   string
}

// IsZero reports whether r holds no reservation.
func (r Reservation) IsZero() bool { return r.Until.IsZero() }

// NewProbeOwner returns a random identifier for one reservation.
func NewProbeOwner() string {
	var raw [8]byte
	_, _ = rand.Read(raw[:])
	return hex.EncodeToString(raw[:])
}

// ReserveProbe records a per-account reservation on st until until.
func ReserveProbe(st State, name string, until time.Time) (State, Reservation) {
	st = st.Clone()
	owner := NewProbeOwner()
	account := st.Account(name)
	account.QuotaProbing = until.UTC()
	account.QuotaProbingOwner = owner
	st.Accounts[name] = account
	return st, Reservation{Account: name, Until: account.QuotaProbing, Owner: owner}
}

// ProbeDue says an idle account may be probed for its quota.
func ProbeDue(spec *Spec, st State, name string, groups []string, now time.Time) bool {
	account := st.Account(name)
	if account.SignInBlocked() || account.Cooling(now) || account.UsageWaiting(now) || !account.LacksReading(spec, groups, now) || !account.Probing(now).IsZero() {
		return false
	}
	return account.QuotaProbedAt.IsZero() || now.Sub(account.QuotaProbedAt) >= spec.limits().ProbeEvery
}

// ClaimProbe takes the turn to probe an idle account, under pool.lock.
func ClaimProbe(spec *Spec, st State, name string, groups []string, now time.Time) (State, Reservation, bool) {
	if !ProbeDue(spec, st, name, groups, now) {
		return st, Reservation{}, false
	}
	st, res := ReserveProbe(st, name, now.Add(spec.limits().Probing))
	account := st.Account(name)
	account.QuotaProbedAt = now
	st.Accounts[name] = account
	return st, res, true
}

// UnknownModelEvents are the events that log models fitting no quota group,
// each once: labels already in the log are left out.
func UnknownModelEvents(spec *Spec, prior []Event, labels []string, account string, now time.Time) []Event {
	logged := map[string]bool{}
	for _, event := range prior {
		if event.Kind == EventUnknownModel {
			logged[event.Model] = true
		}
	}
	var events []Event
	for _, label := range labels {
		if !logged[label] {
			logged[label] = true
			events = append(events, Event{At: now, Kind: EventUnknownModel, Account: account, Model: label,
				Text: fmt.Sprintf("%s reports quota for %q, which fits neither quota group; it is left out", spec.sourceName(), label)})
		}
	}
	return events
}

// QuotaLine is the account's quota in one line, as a test reports it.
func QuotaLine(spec *Spec, st State, name string, now time.Time) string {
	account := st.Account(name)
	var parts []string
	for _, group := range spec.Groups {
		q, ok := account.Reading(spec, group, now)
		if !ok {
			continue
		}
		var limits []string
		for _, w := range q.Live(now) {
			limit := fmt.Sprintf("%s %d%%", strings.ToLower(WindowName(w.Window)), int(w.Fraction*100))
			if !w.HasFixedReset(q.ReadAt) {
				limit += " (" + NotStarted + ")"
			}
			limits = append(limits, limit)
		}
		line := spec.groupShort(group) + ": " + strings.Join(limits, ", ")
		if back := account.HoldUntil(spec, group, now); !back.IsZero() {
			line += " (back " + clock(back, now) + ")"
		}
		parts = append(parts, line+".")
	}
	return strings.Join(parts, " ")
}

// CoolingError explains that the provider asked to wait before another request.
func CoolingError(name string, until time.Time, reason string, now time.Time) error {
	if reason != "" {
		return fmt.Errorf("%s is cooling until %s (%s)", name, clock(until, now), reason)
	}
	return fmt.Errorf("%s is cooling until %s", name, clock(until, now))
}

// UsageWaitError reports that a provider asked to wait before reading usage again.
type UsageWaitError struct {
	Provider string
	Account  string
	Until    time.Time
	Reason   string
	Now      time.Time
}

func (e *UsageWaitError) Error() string {
	provider := e.Provider
	if provider == "" {
		provider = "Provider"
	}
	at := e.Now
	if at.IsZero() {
		at = time.Now().UTC()
	}
	if !e.Until.IsZero() {
		target := "usage"
		if e.Account != "" {
			target = e.Account + " usage"
		}
		if e.Reason != "" {
			return fmt.Sprintf("%s asked to wait before reading %s again, until %s (%s)", provider, target, clock(e.Until, at), e.Reason)
		}
		return fmt.Sprintf("%s asked to wait before reading %s again, until %s", provider, target, clock(e.Until, at))
	}
	if e.Reason != "" {
		return fmt.Sprintf("%s asked to wait (%s)", provider, e.Reason)
	}
	return fmt.Sprintf("%s asked to wait before reading usage again", provider)
}

const maxExplicitUsageWait = 24 * time.Hour

// RecordUsageWait advances an account's usage-read backoff without putting
// jobs into cooldown. Explicit delays are honored directly; otherwise backoff
// doubles from 30s up to 30m.
func RecordUsageWait(a AccountState, retry time.Duration, now time.Time) (AccountState, time.Time) {
	var until time.Time
	if retry > 0 {
		a.UsageRetryStreak = 0
		until = now.Add(min(retry, maxExplicitUsageWait)).UTC()
	} else {
		streak, next := CooldownDeadline(a.UsageRetryStreak, 0, now)
		a.UsageRetryStreak = streak
		until = next.UTC()
	}
	if until.After(a.UsageRetryAt) {
		a.UsageRetryAt = until
	}
	return a, a.UsageRetryAt
}

// ParseRetryAfter parses an HTTP Retry-After header (delta-seconds or HTTP-date).
func ParseRetryAfter(raw string, now time.Time) time.Duration {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0
	}
	if t, err := http.ParseTime(raw); err == nil {
		if d := t.Sub(now); d > 0 {
			return d
		}
		return 0
	}
	if n, err := strconv.ParseFloat(raw, 64); err == nil && n > 0 {
		return time.Duration(math.Ceil(min(n, float64(maxExplicitUsageWait/time.Second)))) * time.Second
	}
	return 0
}

var (
	waitJSONDuration = regexp.MustCompile(`(?i)"(?:retryDelay|retry_after|retryAfter)"\s*:\s*"?(\d+(?:\.\d+)?(?:h|m|s|ms)?)"?`)
	waitGoDuration   = regexp.MustCompile(`(?i)\b(?:in|after)\s+(\d+(?:\.\d+)?(?:h|m|s)(?:\d+(?:\.\d+)?(?:m|s))*)\b`)
	waitWordDuration = regexp.MustCompile(`(?i)\b(?:in|after|retry[-_ ]after[:=\s]*)\s*(\d+(?:\.\d+)?)\s*(seconds?|secs?|s|minutes?|mins?|hours?|hrs?)\b`)
	waitBareRetry    = regexp.MustCompile(`(?i)\bretry[-_ ]after\s*[:=]\s*(\d+(?:\.\d+)?)\b`)
)

// ParseWaitDelay extracts an explicit wait duration from a rate-limit message
// or response body (for example "Try again in 90 seconds" or retryDelay: "45s").
func ParseWaitDelay(text string) time.Duration {
	if text == "" {
		return 0
	}
	if m := waitJSONDuration.FindStringSubmatch(text); m != nil {
		if d := parseWaitToken(m[1]); d > 0 {
			return d
		}
	}
	if m := waitWordDuration.FindStringSubmatch(text); m != nil {
		if n, err := strconv.ParseFloat(m[1], 64); err == nil && n > 0 {
			unit := strings.ToLower(m[2])
			switch {
			case strings.HasPrefix(unit, "h"):
				return time.Duration(math.Ceil(n * float64(time.Hour)))
			case strings.HasPrefix(unit, "m"):
				return time.Duration(math.Ceil(n * float64(time.Minute)))
			default:
				return time.Duration(math.Ceil(n)) * time.Second
			}
		}
	}
	if m := waitGoDuration.FindStringSubmatch(text); m != nil {
		if d, err := time.ParseDuration(strings.ToLower(m[1])); err == nil && d > 0 {
			return d
		}
	}
	if m := waitBareRetry.FindStringSubmatch(text); m != nil {
		if n, err := strconv.ParseFloat(m[1], 64); err == nil && n > 0 {
			return time.Duration(math.Ceil(n)) * time.Second
		}
	}
	return 0
}

func parseWaitToken(token string) time.Duration {
	if d, err := time.ParseDuration(strings.ToLower(token)); err == nil && d > 0 {
		return d
	}
	if n, err := strconv.ParseFloat(token, 64); err == nil && n > 0 {
		return time.Duration(math.Ceil(n)) * time.Second
	}
	return 0
}

func clock(at, now time.Time) string {
	local, today := at.Local(), now.Local()
	if local.YearDay() == today.YearDay() && local.Year() == today.Year() {
		return local.Format("15:04")
	}
	if at.Sub(now) < 6*24*time.Hour {
		return local.Format("Mon 15:04")
	}
	return local.Format("Jan 2 15:04")
}

func dayOrClock(at, now time.Time) string {
	local, today := at.Local(), now.Local()
	if local.YearDay() == today.YearDay() && local.Year() == today.Year() {
		return local.Format("15:04")
	}
	return local.Format("Jan 2")
}

func onDayOrAtClock(at, now time.Time) string {
	local, today := at.Local(), now.Local()
	if local.YearDay() == today.YearDay() && local.Year() == today.Year() {
		return "at " + local.Format("15:04")
	}
	return "on " + local.Format("Jan 2")
}

// RefusalHoldSummary describes a refusal hold whose live bars currently show
// room, in plain language shared by the page and CLI.
func RefusalHoldSummary(heldAt, freeSince, until, now time.Time) string {
	switch {
	case !heldAt.IsZero() && !freeSince.IsZero():
		return fmt.Sprintf("refused %s, readings say free since %s, trying again", onDayOrAtClock(heldAt, now), dayOrClock(freeSince, now))
	case heldAt.IsZero() && !freeSince.IsZero():
		return fmt.Sprintf("held until %s, readings say free since %s, trying again", clock(until, now), dayOrClock(freeSince, now))
	case !heldAt.IsZero():
		return fmt.Sprintf("refused %s, waiting for a fresh reading", onDayOrAtClock(heldAt, now))
	default:
		return "held until " + clock(until, now)
	}
}
