package agypool

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/nklisch/peeragent/internal/gemini"
)

// An account's quota is read from agy's own language server, which every
// `agy acp` the pool starts runs on loopback: its GetUserStatus answer names,
// for each model, the fraction of its window left and when the window resets.
// agy fetches that status as its own client; peeragent asks only the local
// agy, never Google.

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
	// low: below this fraction left, the active account hands its group on
	// to an account with more room before it runs dry. A job's turn often
	// spends a few hundredths of a five-hour window, and a turn that runs dry
	// stops mid-work and is continued elsewhere from its last words, so new
	// jobs leave while the jobs already on it still have room to finish.
	low float64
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
	ask:        3 * time.Second,
	up:         8 * time.Second,
	probe:      45 * time.Second,
	choose:     45 * time.Second,
	probing:    60 * time.Second,
	stop:       10 * time.Second,
	scan:       5 * time.Second,
	newestKept: 24 * time.Hour,
}

// Quota is one quota group's reading on one account.
type Quota struct {
	// Fraction is the share of the window left, 0 to 1.
	Fraction float64 `json:"fraction"`
	// ResetAt is when agy says the window resets. While the group is unused
	// it is a window from now, not a moment anything waits for.
	ResetAt time.Time `json:"reset_at,omitzero"`
	ReadAt  time.Time `json:"read_at"`
	Source  string    `json:"source"`
}

// GroupQuota is one quota group as one reading saw it.
type GroupQuota struct {
	Fraction float64
	ResetAt  time.Time
}

// Readings are one GetUserStatus answer by quota group, with the labels of
// models that fit no group. At is when the read began: readings are ordered
// by it, never by when they reach the store.
type Readings struct {
	Groups  map[string]GroupQuota
	Unknown []string
	At      time.Time
}

// errNoQuota says agy answered without any model's quota: its language
// server is up but has not fetched the status yet.
var errNoQuota = errors.New("agy's status names no model quota yet")

// userStatus is the part of GetUserStatus's answer the pool reads. The
// answer also names the Google account; those fields are never decoded.
type userStatus struct {
	UserStatus *struct {
		CascadeModelConfigData struct {
			ClientModelConfigs []struct {
				Label     string `json:"label"`
				QuotaInfo *struct {
					RemainingFraction *float64 `json:"remainingFraction"`
					ResetTime         string   `json:"resetTime"`
				} `json:"quotaInfo"`
			} `json:"clientModelConfigs"`
		} `json:"cascadeModelConfigData"`
	} `json:"userStatus"`
}

// ParseUserStatus reads each quota group's fraction left and reset from
// GetUserStatus's answer: a group's reading is its lowest model's. agy
// writes protobuf's JSON, which leaves a zero out, so a model with a reset
// and no fraction has none left. A model whose label fits no group is named
// in Unknown and left out. Errors never quote the answer.
func ParseUserStatus(body []byte) (Readings, error) {
	var status userStatus
	if err := json.Unmarshal(body, &status); err != nil {
		return Readings{}, errors.New("agy's status is not the JSON expected")
	}
	if status.UserStatus == nil {
		return Readings{}, errors.New("agy's answer carries no user status")
	}
	out := Readings{Groups: map[string]GroupQuota{}}
	seen := map[string]bool{}
	for _, model := range status.UserStatus.CascadeModelConfigData.ClientModelConfigs {
		info := model.QuotaInfo
		if info == nil {
			continue
		}
		reset, err := time.Parse(time.RFC3339, info.ResetTime)
		if info.ResetTime != "" && err != nil {
			continue
		}
		var fraction float64
		switch {
		case info.RemainingFraction != nil:
			fraction = min(max(*info.RemainingFraction, 0), 1)
		case !reset.IsZero():
			fraction = 0
		default:
			continue
		}
		group := labelGroup(model.Label)
		if group == "" {
			if !seen[model.Label] {
				seen[model.Label] = true
				out.Unknown = append(out.Unknown, model.Label)
			}
			continue
		}
		if have, ok := out.Groups[group]; !ok || fraction < have.Fraction {
			out.Groups[group] = GroupQuota{Fraction: fraction, ResetAt: reset.UTC()}
		}
	}
	if len(out.Groups) == 0 {
		return out, errNoQuota
	}
	return out, nil
}

// labelGroup is the quota group of a model agy names by label ("Gemini 4
// Neon (High)", "Claude Opus 5.5 (Medium)"), or "" when it fits neither.
func labelGroup(label string) string {
	lower := strings.ToLower(strings.TrimSpace(label))
	switch {
	case strings.HasPrefix(lower, "gemini"):
		return gemini.QuotaGroupGemini
	case strings.HasPrefix(lower, "claude"), strings.HasPrefix(lower, "gpt"):
		return gemini.QuotaGroupNonGoogle
	}
	return ""
}

// ApplyQuota keeps a reading of account name, stamped with when it was read
// (readings.At, else now). A group's reading taken before the newest it has
// seen is dropped, even once that reading is gone with its window: jobs and
// probes finish in any order, and a reading from before a reset never holds
// after it. A reset a used window names
// is a reset agy named, kept as a quota stop's is; an unused window's reset
// is only a window from now and is not kept. A reading never lifts a hold a
// stop set: Antigravity's limit on non-Google models can stop an account
// whose models still read full.
func ApplyQuota(st State, name string, readings Readings, source string, now time.Time) State {
	at := readings.At
	if at.IsZero() {
		at = now
	}
	at = at.UTC()
	st = st.clone()
	account := st.account(name)
	for _, group := range Groups {
		reading, ok := readings.Groups[group]
		if !ok {
			continue
		}
		state := account.Groups[group]
		if state.NewestRead.After(at) || state.Quota != nil && state.Quota.ReadAt.After(at) {
			continue
		}
		state.NewestRead = at
		state.Quota = &Quota{Fraction: reading.Fraction, ResetAt: reading.ResetAt, ReadAt: at, Source: source}
		if reading.Fraction < 1 && reading.ResetAt.After(at) {
			state.Resets = addReset(state.Resets, Reset{At: reading.ResetAt, Told: at})
		}
		account.Groups[group] = state
	}
	st.Accounts[name] = account
	return st
}

// reading is the group's reading while it counts: fresh, for a window that
// has not reset since, and on a host that reads quota (a state file carried
// from another machine steers nothing here).
func (a AccountState) reading(group string, now time.Time) (Quota, bool) {
	q := a.Groups[group].Quota
	if q == nil || !QuotaReadable() || now.Sub(q.ReadAt) > quotaLimits.fresh || !q.ResetAt.IsZero() && !now.Before(q.ResetAt) {
		return Quota{}, false
	}
	return *q, true
}

// dryUntil is the reset of a group a fresh reading found empty; zero when it
// did not.
func (a AccountState) dryUntil(group string, now time.Time) time.Time {
	if q, ok := a.reading(group, now); ok && q.Fraction <= 0 && q.ResetAt.After(now) {
		return q.ResetAt
	}
	return time.Time{}
}

// low says a fresh reading found the group below the threshold.
func (a AccountState) low(group string, now time.Time) bool {
	q, ok := a.reading(group, now)
	return ok && q.Fraction < quotaLimits.low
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
		return "agy reports none of this quota left"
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
