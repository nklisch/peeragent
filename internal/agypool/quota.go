package agypool

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nklisch/peeragent/internal/gemini"
)

// An account's quota is read from agy's own language server, which every
// `agy acp` the pool starts runs on loopback: its RetrieveUserQuotaSummary
// answer names, for each quota group, each limit (weekly, 5-hour) with the
// share left and when it refills, as the desktop app shows them. agy fetches
// the summary as its own client; peeragent asks only the local agy, never
// Google, and never claims a banked reset (ClaimBankedQuotaReset spends one).

// Where a quota reading came from.
const (
	// QuotaFromJob: the agy a job's attempt runs on.
	QuotaFromJob = "job"
	// QuotaFromProbe: an agy started on an idle account only to ask.
	QuotaFromProbe = "probe"
)

// quotaLimits bound how often quota is read and how long a reading counts.
// All are starting values.
var quotaLimits = struct {
	// jobEvery: a running job's agy is asked at most this often per account,
	// and again as each attempt ends. A loopback call to a process already
	// running costs nothing that matters.
	jobEvery time.Duration
	// probeEvery: an idle account gets a short-lived agy started to ask at
	// most this often. A start costs a few seconds and a process; it sends
	// no prompt and spends no quota.
	probeEvery time.Duration
	// fresh: a reading older than this holds nothing and moves nothing; it
	// only orders. It matches probeEvery, so a stale reading is one a probe
	// may replace.
	fresh time.Duration
	// low: below this fraction left of a short limit (the 5-hour one), the
	// active account hands its group on to an account with more room before
	// it runs dry. A job's turn often spends a few hundredths of a five-hour
	// window, and a turn that runs dry stops mid-work and is continued
	// elsewhere from its last words, so new jobs leave while the jobs already
	// on it still have room to finish. A short limit refills within hours, so
	// what it leaves is not lost.
	low float64
	// lowWeekly: the same for the weekly limit. What a weekly limit leaves at
	// its reset is lost, and a turn spends a small share of a week, so the
	// account is drained: it hands on only once the limit is spent, and the
	// one turn that runs dry continues elsewhere.
	lowWeekly float64
	// ask bounds one request to agy's language server; up how long a
	// probe's agy may take to answer with quota once its session is open (it
	// answers within a second on agy 1.5.21); probe one whole probe: start,
	// open a session, wait for the server, ask, stop.
	ask, up, probe time.Duration
	// choose bounds the probes the chooser waits for before it decides.
	choose time.Duration
	// probing is how long a probe keeps its account from jobs at most, from
	// the moment its claim is made, after the job index is read. The probe
	// runs inside it: its agy is stopped (stop before the end) by
	// construction, so no job meets it. A probe that ends clears the mark at
	// once; one whose process died leaves it to lapse.
	probing time.Duration
	// stop is what a probe leaves of its reservation for stopping its agy:
	// a group kill, the exit, two seconds of output drain, the reap.
	stop time.Duration
	// scan bounds the job-index read a probe's claim makes under the lock:
	// an index slower than this claims nothing.
	scan time.Duration
	// newestKept is how long a group remembers its newest reading's time
	// after the reading itself is gone, so a reading taken before it, still
	// on its way, is refused. No read is in flight this long.
	newestKept time.Duration
}{
	jobEvery:   time.Minute,
	probeEvery: 10 * time.Minute,
	fresh:      10 * time.Minute,
	low:        0.10,
	lowWeekly:  0,
	ask:        3 * time.Second,
	up:         8 * time.Second,
	probe:      45 * time.Second,
	choose:     45 * time.Second,
	probing:    60 * time.Second,
	stop:       10 * time.Second,
	scan:       5 * time.Second,
	newestKept: 24 * time.Hour,
}

// Quota is one quota group's reading on one account: each of the group's
// limits (Antigravity keeps a weekly and a 5-hour one), as agy reported it.
type Quota struct {
	Windows []Window  `json:"windows"`
	ReadAt  time.Time `json:"read_at"`
	Source  string    `json:"source"`
}

// Window is one limit of a quota group.
type Window struct {
	// ID is agy's bucket id (gemini-weekly, 3p-5h) and Window its length
	// (weekly, 5h, daily).
	ID     string `json:"id"`
	Window string `json:"window"`
	// Fraction is the share left, 0 to 1. A limit agy counts in units
	// instead has Amount, and Fraction 1 while any is left.
	Fraction float64 `json:"fraction"`
	Amount   *int64  `json:"amount,omitempty"`
	// ResetAt is when agy says the limit refills. While it is unused it is a
	// window from now, not a moment anything waits for.
	ResetAt time.Time `json:"reset_at,omitzero"`
}

// live are the windows a reading still says something about at now: those
// whose reset has not passed. A window that has reset is full again.
func (q Quota) live(now time.Time) []Window {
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
	for _, w := range q.live(now) {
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

// Readings are one RetrieveUserQuotaSummary answer by quota group, with the
// names of groups that fit neither of the pool's, and how many banked resets
// the account could claim in the desktop app (the pool never claims one). At
// is when the read began: readings are ordered by it, never by when they
// reach the store.
type Readings struct {
	Groups  map[string]GroupQuota
	Unknown []string
	Banked  int
	At      time.Time
}

// errNoQuota says agy answered without any group's quota: its language
// server is up but has not fetched the summary yet.
var errNoQuota = errors.New("agy's quota summary names no group yet")

// quotaSummary is the part of RetrieveUserQuotaSummary's answer the pool
// reads; nothing else in it is decoded.
type quotaSummary struct {
	Response *struct {
		Groups []struct {
			DisplayName string `json:"displayName"`
			Buckets     []struct {
				BucketID          string          `json:"bucketId"`
				Window            string          `json:"window"`
				RemainingFraction *float64        `json:"remainingFraction"`
				RemainingAmount   json.RawMessage `json:"remainingAmount"`
				Disabled          bool            `json:"disabled"`
				ResetTime         string          `json:"resetTime"`
			} `json:"buckets"`
		} `json:"groups"`
		BankedResets []struct {
			Claimable      bool `json:"claimable"`
			RemainingCount int  `json:"remainingCount"`
		} `json:"bankedResets"`
	} `json:"response"`
}

// ParseQuotaSummary reads each quota group's limits from
// RetrieveUserQuotaSummary's answer. A group is mapped by its display name;
// one that fits neither of the pool's groups is named in Unknown and left
// out. A disabled bucket is left out. A bucket with neither a fraction nor an
// amount has none left (protobuf's JSON leaves a zero out). Errors never
// quote the answer.
func ParseQuotaSummary(body []byte) (Readings, error) {
	var summary quotaSummary
	if err := json.Unmarshal(body, &summary); err != nil {
		return Readings{}, errors.New("agy's quota summary is not the JSON expected")
	}
	if summary.Response == nil {
		return Readings{}, errors.New("agy's answer carries no quota summary")
	}
	out := Readings{Groups: map[string]GroupQuota{}}
	for _, banked := range summary.Response.BankedResets {
		if banked.Claimable {
			out.Banked += max(banked.RemainingCount, 1)
		}
	}
	for _, g := range summary.Response.Groups {
		group := summaryGroup(g.DisplayName)
		if group == "" {
			if !slices.Contains(out.Unknown, g.DisplayName) {
				out.Unknown = append(out.Unknown, g.DisplayName)
			}
			continue
		}
		var windows []Window
		for _, b := range g.Buckets {
			if b.Disabled {
				continue
			}
			w := Window{ID: b.BucketID, Window: b.Window}
			if b.ResetTime != "" {
				reset, err := time.Parse(time.RFC3339, b.ResetTime)
				if err != nil {
					continue
				}
				w.ResetAt = reset.UTC()
			}
			switch amount, ok := parseAmount(b.RemainingAmount); {
			case b.RemainingFraction != nil:
				w.Fraction = min(max(*b.RemainingFraction, 0), 1)
			case ok:
				w.Amount = &amount
				if amount > 0 {
					w.Fraction = 1
				}
			}
			windows = append(windows, w)
		}
		if len(windows) > 0 {
			out.Groups[group] = GroupQuota{Windows: windows}
		}
	}
	if len(out.Groups) == 0 {
		return out, errNoQuota
	}
	return out, nil
}

// parseAmount reads protobuf's JSON int64: a string, or a number.
func parseAmount(raw json.RawMessage) (int64, bool) {
	if len(raw) == 0 || string(raw) == "null" {
		return 0, false
	}
	var text string
	if json.Unmarshal(raw, &text) != nil {
		text = string(raw)
	}
	n, err := strconv.ParseInt(strings.TrimSpace(text), 10, 64)
	return n, err == nil
}

// summaryGroup is the pool's quota group for one of agy's ("Gemini Models",
// "Claude and GPT models"), or "" when it fits neither.
func summaryGroup(name string) string {
	lower := strings.ToLower(name)
	switch {
	case strings.Contains(lower, "gemini"):
		return gemini.QuotaGroupGemini
	case strings.Contains(lower, "claude"), strings.Contains(lower, "gpt"):
		return gemini.QuotaGroupNonGoogle
	}
	return ""
}

// ApplyQuota keeps a reading of account name, stamped with when it was read
// (readings.At, else now). A group's reading taken before the newest it has
// seen is dropped, even once that reading is gone with its windows: jobs and
// probes finish in any order, and a reading from before a reset never holds
// after it. The reset of the window that binds, when it is in use, is a reset
// agy named and kept as a quota stop's is; an unused window's reset is only a
// window from now and is not kept. A reading never lifts a hold a stop set.
func ApplyQuota(st State, name string, readings Readings, source string, now time.Time) State {
	at := readings.At
	if at.IsZero() {
		at = now
	}
	at = at.UTC()
	st = st.clone()
	account := st.account(name)
	newest := false
	for _, group := range Groups {
		reading, ok := readings.Groups[group]
		if !ok {
			continue
		}
		state := account.Groups[group]
		if state.NewestRead.After(at) || state.Quota != nil && state.Quota.ReadAt.After(at) {
			continue
		}
		newest = true
		state.NewestRead = at
		q := &Quota{Windows: slices.Clone(reading.Windows), ReadAt: at, Source: source}
		state.Quota = q
		if low, ok := q.Lowest(at); ok && low.Fraction < 1 && low.ResetAt.After(at) {
			state.Resets = addReset(state.Resets, Reset{At: low.ResetAt, Told: at})
		}
		if state.Prime != nil && (state.Prime.Failures > 0 || state.Prime.Error != "") {
			for _, w := range q.live(at) {
				if w.Window == "weekly" && w.Fraction < 1 && w.ResetAt.After(at) {
					state.Prime.Failures, state.Prime.FailedAt, state.Prime.Error = 0, time.Time{}, ""
					if state.Prime.empty() {
						state.Prime = nil
					}
					break
				}
			}
		}
		account.Groups[group] = state
	}
	if newest {
		account.BankedResets = readings.Banked
	}
	st.Accounts[name] = account
	return st
}

// reading is the group's reading while it counts: fresh, with a window that
// has not reset since, and on a host that reads quota (a state file carried
// from another machine steers nothing here).
func (a AccountState) reading(group string, now time.Time) (Quota, bool) {
	q := a.Groups[group].Quota
	if q == nil || !QuotaReadable() || now.Sub(q.ReadAt) > quotaLimits.fresh || len(q.live(now)) == 0 {
		return Quota{}, false
	}
	return *q, true
}

// dryUntil is when a group a fresh reading found empty has room again: the
// latest reset among its empty windows; zero when none is empty.
func (a AccountState) dryUntil(group string, now time.Time) time.Time {
	q, ok := a.reading(group, now)
	if !ok {
		return time.Time{}
	}
	var until time.Time
	for _, w := range q.live(now) {
		if w.Fraction <= 0 && w.ResetAt.After(until) {
			until = w.ResetAt
		}
	}
	return until
}

// low says a fresh reading found one of the group's live limits below its
// threshold (lowFor).
func (a AccountState) low(group string, now time.Time) bool {
	_, ok := a.lowWindow(group, now)
	return ok
}

// lowWindow is the live limit of a fresh reading below its threshold, the
// emptiest where several are.
func (a AccountState) lowWindow(group string, now time.Time) (Window, bool) {
	q, ok := a.reading(group, now)
	if !ok {
		return Window{}, false
	}
	var found Window
	seen := false
	for _, w := range q.live(now) {
		if w.Fraction < lowFor(w) && (!seen || w.Fraction < found.Fraction) {
			found, seen = w, true
		}
	}
	return found, seen
}

// lowFor is the share left below which a limit hands its account's group on:
// quotaLimits.lowWeekly for a weekly limit, quotaLimits.low for a shorter one.
func lowFor(w Window) float64 {
	if w.Window == "weekly" {
		return quotaLimits.lowWeekly
	}
	return quotaLimits.low
}

// NotStarted is what a full limit says in place of its reset: agy's reset
// for an unused limit is only the read time plus its length.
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

// holdUntil is when the group takes jobs again: the later of a stop's hold
// and an empty fresh reading's reset; zero when neither holds it.
func (a AccountState) holdUntil(group string, now time.Time) time.Time {
	var until time.Time
	if held := a.Groups[group].HeldUntil; now.Before(held) {
		until = held
	}
	if dry := a.dryUntil(group, now); dry.After(until) {
		until = dry
	}
	return until
}

// holdReason is what holds the group, in words.
func (a AccountState) holdReason(group string, now time.Time) string {
	state := a.Groups[group]
	if now.Before(state.HeldUntil) && state.Stop != "" {
		return state.Stop
	}
	if !a.dryUntil(group, now).IsZero() {
		q, _ := a.reading(group, now)
		var spent []string
		for _, w := range q.live(now) {
			if w.Fraction <= 0 {
				spent = append(spent, strings.ToLower(WindowName(w.Window)))
			}
		}
		return "agy reports the " + strings.Join(spent, " and ") + " limit used up"
	}
	return state.Stop
}

// lacksReading says some of groups has no reading that counts.
func (a AccountState) lacksReading(groups []string, now time.Time) bool {
	for _, group := range groups {
		if _, ok := a.reading(group, now); !ok {
			return true
		}
	}
	return false
}

// probing is when the probe in flight on the account ends at the latest;
// zero when none is.
func (a AccountState) probing(now time.Time) time.Time {
	if now.Before(a.QuotaProbing) {
		return a.QuotaProbing
	}
	return time.Time{}
}

// claimJobRead takes the turn to ask a running job's agy, at most once per
// jobEvery per account across every job.
func claimJobRead(st State, name string, now time.Time) (State, bool) {
	account := st.account(name)
	if !account.QuotaAskedAt.IsZero() && now.Sub(account.QuotaAskedAt) < quotaLimits.jobEvery {
		return st, false
	}
	st = st.clone()
	account = st.account(name)
	account.QuotaAskedAt = now
	st.Accounts[name] = account
	return st, true
}

// probeDue says an idle account may have an agy started to read its quota:
// it is signed in, one of groups has no reading that counts, no probe is in
// flight, and it was not probed within probeEvery.
func probeDue(st State, name string, groups []string, now time.Time) bool {
	account := st.account(name)
	if account.signInBlocked() || !account.lacksReading(groups, now) || !account.probing(now).IsZero() {
		return false
	}
	return account.QuotaProbedAt.IsZero() || now.Sub(account.QuotaProbedAt) >= quotaLimits.probeEvery
}

// claimProbe takes the turn to probe an idle account, under pool.lock with
// the job index read in the same step: no job runs on it, and until the
// probe ends (or probing lapses) no job takes it.
func claimProbe(st State, name string, groups []string, now time.Time) (State, bool) {
	if !probeDue(st, name, groups, now) {
		return st, false
	}
	st = st.clone()
	account := st.account(name)
	account.QuotaProbedAt = now
	account.QuotaProbing = now.Add(quotaLimits.probing)
	st.Accounts[name] = account
	return st, true
}

// unknownModelEvents are the events that log models fitting no quota group,
// each once: labels already in the log are left out.
func unknownModelEvents(prior []Event, labels []string, account string, now time.Time) []Event {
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
				Text: fmt.Sprintf("agy reports quota for %q, which fits neither quota group; it is left out", label)})
		}
	}
	return events
}
