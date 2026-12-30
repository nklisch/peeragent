package accountpool

import (
	"slices"
	"time"

	"github.com/nklisch/peeragent/internal/jobs"
)

// RunningJob is a job whose record names the account and whose worker is
// alive, read from the job index.
type RunningJob struct {
	JobID     string    `json:"job_id"`
	CWD       string    `json:"cwd"`
	Model     string    `json:"model,omitempty"`
	Group     string    `json:"group,omitempty"`
	StartedAt time.Time `json:"started_at,omitzero"`
}

// Status is what `<pool> status` shows, and what --json gives callers and the page.
type Status struct {
	Orders        []SpendOrder    `json:"orders"`
	ResetEvents   []Event         `json:"reset_events,omitempty"`
	Root          string          `json:"root"`
	Now           time.Time       `json:"now"`
	QuotaReadable bool            `json:"quota_readable"`
	QuotaNote     string          `json:"quota_note,omitempty"`
	QuotaLow      float64         `json:"quota_low"`
	Groups        []GroupStatus   `json:"groups"`
	Accounts      []AccountStatus `json:"accounts"`
}

// GroupStatus sums up one quota group across the accounts jobs can choose.
type GroupStatus struct {
	Group     string           `json:"group"`
	Label     string           `json:"label"`
	Models    []string         `json:"models"`
	Active    string           `json:"active,omitempty"`
	Ready     int              `json:"ready"`
	Spent     int              `json:"spent"`
	Waiting   int              `json:"waiting,omitempty"`
	Cooling   int              `json:"cooling"`
	SignIn    int              `json:"needs_sign_in"`
	FirstBack time.Time        `json:"first_back,omitzero"`
	NextPrime *NextPrimeStatus `json:"next_prime,omitempty"`
}

// NextPrimeStatus is the next scheduled priming job for a quota group.
type NextPrimeStatus struct {
	Account string    `json:"account"`
	At      time.Time `json:"at"`
	Due     bool      `json:"due,omitempty"`
	Running bool      `json:"running,omitempty"`
}

// AccountStatus is one account and its groups.
type AccountStatus struct {
	ScheduledResets map[string]ResetSchedule `json:"scheduled_resets,omitempty"`
	PlannedResets   map[string]bool          `json:"planned_resets,omitempty"`
	UsageFailedAt   time.Time                `json:"usage_failed_at,omitzero"`
	Name            string                   `json:"name"`
	Priority        int                      `json:"priority"`
	Enabled         bool                     `json:"enabled"`
	Automatic       bool                     `json:"automatic"`
	ExternalHome    bool                     `json:"external_home,omitempty"`
	SignIn          string                   `json:"sign_in"`
	SignInSince     time.Time                `json:"sign_in_since,omitzero"`
	VerificationURL string                   `json:"verification_url,omitempty"`
	CooldownUntil   time.Time                `json:"cooldown_until,omitzero"`
	CooldownReason  string                   `json:"cooldown_reason,omitempty"`
	UsageRetryAt    time.Time                `json:"usage_retry_at,omitzero"`
	LastUsedAt      time.Time                `json:"last_used_at,omitzero"`
	QuotaProbedAt   time.Time                `json:"quota_probed_at,omitzero"`
	BankedResets    int                      `json:"banked_resets,omitempty"`
	ResetOptions    *ResetOptions            `json:"reset_options,omitempty"`
	Thresholds      ResolvedThresholds       `json:"thresholds"`
	QuotaProbeDue   bool                     `json:"quota_probe_due,omitempty"`
	Groups          []AccountGroupStatus     `json:"groups"`
	Running         []RunningJob             `json:"running"`
}

// AccountGroupStatus is one quota group on one account.
type AccountGroupStatus struct {
	FirstByCredit time.Time    `json:"first_by_credit,omitzero"`
	Group         string       `json:"group"`
	State         string       `json:"state"`
	Active        bool         `json:"active,omitempty"`
	HeldAt        time.Time    `json:"held_at,omitzero"`
	HeldUntil     time.Time    `json:"held_until,omitzero"`
	FreeSince     time.Time    `json:"free_since,omitzero"`
	RefusalHeld   bool         `json:"refusal_held,omitempty"`
	Stop          string       `json:"stop,omitempty"`
	NextReset     time.Time    `json:"next_reset,omitzero"`
	Slot          time.Time    `json:"slot,omitzero"`
	SlotHoldUntil time.Time    `json:"slot_hold_until,omitzero"`
	Priming       *PrimeStatus `json:"priming,omitempty"`
	Quota         *QuotaView   `json:"quota,omitempty"`
}

// PrimeStatus is a priming job's live or failed state for one account and group.
type PrimeStatus struct {
	State       string    `json:"state"`
	Attempts    int       `json:"attempts,omitempty"`
	MaxRetries  int       `json:"max_retries,omitempty"`
	NextRetry   int       `json:"next_retry,omitempty"`
	NextRetryAt time.Time `json:"next_retry_at,omitzero"`
	At          time.Time `json:"at,omitzero"`
	Error       string    `json:"error,omitempty"`
}

// QuotaView is a reading as the page shows it.
type QuotaView struct {
	Quota
	Lowest *Window `json:"lowest,omitempty"`
	Stale  bool    `json:"stale,omitempty"`
	Low    bool    `json:"low,omitempty"`
}

// View builds the status at now.
func View(spec *Spec, cfg Config, st State, running map[string][]RunningJob, now time.Time) Status {
	readable := spec.quotaReadable()
	pLimits := spec.pLimits()
	status := Status{Now: now, Accounts: []AccountStatus{}, Groups: []GroupStatus{}, QuotaReadable: readable, QuotaLow: spec.limits().Low}
	if !status.QuotaReadable {
		status.QuotaNote = spec.QuotaUnreadableNote
	}
	plans := map[string]SlotPlan{}
	if status.QuotaReadable {
		for _, group := range spec.Groups {
			plans[group] = PlanGroup(spec, cfg, st, group, now)
		}
	}
	for _, account := range cfg.Accounts {
		state := st.Account(account.Name)
		view := AccountStatus{
			PlannedResets:   account.PlannedResets,
			ScheduledResets: account.ScheduledResets,
			UsageFailedAt:   state.UsageFailedAt,
			Name:            account.Name,
			Priority:        account.Priority,
			Enabled:         account.Enabled,
			Automatic:       account.Automatic,
			ExternalHome:    account.Home != "",
			SignIn:          "signed_in",
			LastUsedAt:      state.LastUsedAt,
			QuotaProbedAt:   state.QuotaProbedAt,
			BankedResets:    state.BankedResets,
			ResetOptions:    state.ResetOptions.Clone(),
			Thresholds:      ResolveThresholds(spec, account),
			QuotaProbeDue:   readable && ProbeDue(spec, st, account.Name, spec.Groups, now),
			Running:         running[account.Name],
		}
		if view.Running == nil {
			view.Running = []RunningJob{}
		}
		switch {
		case state.NeedsVerification != nil:
			view.SignIn, view.SignInSince, view.VerificationURL = "needs_verification", state.NeedsVerification.Since, state.NeedsVerification.URL
		case !state.NeedsSignIn.IsZero():
			view.SignIn, view.SignInSince = "needs_sign_in", state.NeedsSignIn
		}
		if state.Cooling(now) {
			view.CooldownUntil, view.CooldownReason = state.CooldownUntil, state.CooldownReason
		}
		if state.UsageWaiting(now) {
			view.UsageRetryAt = state.UsageRetryAt
		}
		for _, group := range spec.Groups {
			groupState := state.Groups[group]
			entry := AccountGroupStatus{Group: group, State: "ready", Active: st.Active[group] == account.Name}
			entry.NextReset, _ = NextReset(groupState.Resets, now)
			if state.HeldFor(spec, account, group, now, true) {
				entry.HeldUntil, entry.Stop = state.HoldUntilFor(spec, account, group, now, true), state.HoldReasonFor(spec, account, group, now, true)
				if now.Before(groupState.HeldUntil) {
					entry.HeldAt = groupState.HeldAt
				}
			}
			var slotHold time.Time
			if status.QuotaReadable {
				if slot, ok := plans[group].SlotFor(account.Name); ok {
					entry.Slot = slot.NextSlot
					slotHold = slot.HeldUntil
					entry.SlotHoldUntil = slotHold
				}
			}
			if p := groupState.Prime; p != nil {
				switch {
				case p.InFlight(now):
					entry.Priming = &PrimeStatus{State: "running", Attempts: p.Failures + 1, MaxRetries: len(pLimits.RetryDelays), At: now}
				case p.ExhaustedFor(spec, cfg, st, account.Name, group, now):
					entry.Priming = &PrimeStatus{State: "failed", Attempts: p.Failures, MaxRetries: len(pLimits.RetryDelays), At: p.FailedAt, Error: p.Error}
				default:
					if retryNum, retryAt, ok := p.NextRetry(spec, cfg, st, account.Name, group, now); ok {
						entry.Priming = &PrimeStatus{
							State:       "retrying",
							Attempts:    p.Failures,
							MaxRetries:  len(pLimits.RetryDelays),
							NextRetry:   retryNum,
							NextRetryAt: retryAt,
							At:          p.FailedAt,
							Error:       p.Error,
						}
					}
				}
			}
			if q := groupState.Quota; q != nil && len(q.Windows) > 0 && state.UsageFailedAt.IsZero() {
				_, counts := state.Reading(spec, group, now)
				qv := QuotaView{Quota: *q, Stale: !counts, Low: state.LowForAccount(spec, account, group, now)}
				qv.Windows = q.Live(now)
				if low, ok := q.Lowest(now); ok {
					qv.Lowest = &low
				}
				entry.Quota = &qv
			}
			switch {
			case !account.Enabled:
				entry.State = "disabled"
			case state.HeldFor(spec, account, group, now, true):
				if refusalHeld, heldAt, freeSince := state.RefusalHeld(spec, account, group, now); refusalHeld {
					entry.State = "held"
					entry.HeldAt = heldAt
					entry.FreeSince = freeSince
					entry.RefusalHeld = true
				} else if state.HeldFor(spec, account, group, now, false) {
					entry.State = "spent"
				} else {
					entry.State = "at_limit"
				}
			case state.NeedsVerification != nil:
				entry.State = "needs_verification"
			case !state.NeedsSignIn.IsZero():
				entry.State = "needs_sign_in"
			case state.Cooling(now):
				entry.State = "cooling"
			case !slotHold.IsZero():
				entry.State = "waiting"
			}
			view.Groups = append(view.Groups, entry)
		}
		status.Accounts = append(status.Accounts, view)
	}
	for i, group := range spec.Groups {
		summary := GroupStatus{Group: group, Label: spec.groupLabel(group), Models: spec.GroupModels[group], Active: st.Active[group]}
		status.Orders = append(status.Orders, spendOrder(spec, cfg, st, status.Accounts, i, now))
		for j, account := range cfg.Accounts {
			if !account.Enabled || !account.Automatic {
				continue
			}
			switch status.Accounts[j].Groups[i].State {
			case "ready":
				summary.Ready++
			case "spent", "held", "at_limit":
				summary.Spent++
			case "waiting":
				summary.Waiting++
			case "cooling":
				summary.Cooling++
			default:
				summary.SignIn++
			}
		}
		summary.FirstBack, _ = FirstBack(spec, cfg, st, group, now)
		if status.QuotaReadable {
			if next := plans[group].NextPrime; next != nil {
				np := &NextPrimeStatus{
					Account: next.Account,
					At:      next.NextSlot,
					Due:     next.DueNow,
				}
				if p := st.Account(next.Account).Groups[group].Prime; p.InFlight(now) {
					np.Running = true
				}
				summary.NextPrime = np
			}
		}
		status.Groups = append(status.Groups, summary)
	}
	return status
}

// RunningJobsForAgent reads the job index for running jobs of the given agent
// that name a pool account and whose worker is alive.
func RunningJobsForAgent(agent string, groupForModel func(string) string) (map[string][]RunningJob, error) {
	entries, err := jobs.RunningIndex()
	if err != nil {
		return nil, err
	}
	running := map[string][]RunningJob{}
	for _, entry := range entries {
		if entry.Account == "" || entry.Status != jobs.StatusRunning || entry.Worker == nil || entry.Worker.Gone() {
			continue
		}
		if agent != "" && entry.Agent != "" && entry.Agent != agent {
			continue
		}
		if agent == "codex" && entry.Agent != "codex" {
			continue
		}
		group := ""
		if groupForModel != nil {
			group = groupForModel(entry.Model)
		}
		running[entry.Account] = append(running[entry.Account], RunningJob{
			JobID: entry.ID, CWD: entry.CWD, Model: entry.Model, Group: group, StartedAt: entry.StartedAt,
		})
	}
	for _, list := range running {
		slices.SortFunc(list, func(a, b RunningJob) int { return a.StartedAt.Compare(b.StartedAt) })
	}
	return running, nil
}
