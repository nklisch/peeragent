package agypool

import "time"

// RunningJob is a job whose record names the account and whose worker is
// alive, read from the job index.
type RunningJob struct {
	JobID     string    `json:"job_id"`
	CWD       string    `json:"cwd"`
	Model     string    `json:"model,omitempty"`
	Group     string    `json:"group,omitempty"`
	StartedAt time.Time `json:"started_at,omitzero"`
}

// Status is what `agy-pool status` shows, and what --json gives the picker
// and the page.
type Status struct {
	Root string    `json:"root"`
	Now  time.Time `json:"now"`
	// QuotaReadable says this host reads quota from agy; QuotaNote says why
	// not when it does not.
	QuotaReadable bool            `json:"quota_readable"`
	QuotaNote     string          `json:"quota_note,omitempty"`
	QuotaLow      float64         `json:"quota_low"`
	Groups        []GroupStatus   `json:"groups"`
	Accounts      []AccountStatus `json:"accounts"`
}

// GroupStatus sums up one quota group across the accounts jobs can choose.
type GroupStatus struct {
	Group   string   `json:"group"`
	Label   string   `json:"label"`
	Models  []string `json:"models"`
	Active  string   `json:"active,omitempty"`
	Ready   int      `json:"ready"`
	Spent   int      `json:"spent"`
	Waiting int      `json:"waiting,omitempty"`
	Cooling int      `json:"cooling"`
	SignIn  int      `json:"needs_sign_in"`
	// FirstBack is when the first spent, waiting or cooling account takes the
	// group again, set while none is ready.
	FirstBack time.Time `json:"first_back,omitzero"`
	// NextPrime names the next account and time the pool will prime in this
	// group.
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
	Name      string `json:"name"`
	Priority  int    `json:"priority"`
	Enabled   bool   `json:"enabled"`
	Automatic bool   `json:"automatic"`
	// SignIn is signed_in, needs_sign_in or needs_verification.
	SignIn          string    `json:"sign_in"`
	SignInSince     time.Time `json:"sign_in_since,omitzero"`
	VerificationURL string    `json:"verification_url,omitempty"`
	CooldownUntil   time.Time `json:"cooldown_until,omitzero"`
	CooldownReason  string    `json:"cooldown_reason,omitempty"`
	LastUsedAt      time.Time `json:"last_used_at,omitzero"`
	QuotaProbedAt   time.Time `json:"quota_probed_at,omitzero"`
	// BankedResets is how many banked resets agy says the account could
	// claim in the desktop app; the pool never claims one.
	BankedResets int `json:"banked_resets,omitempty"`
	// QuotaProbeDue says an idle account may be probed for its quota now.
	QuotaProbeDue bool                 `json:"quota_probe_due,omitempty"`
	Groups        []AccountGroupStatus `json:"groups"`
	Running       []RunningJob         `json:"running"`
}

// AccountGroupStatus is one quota group on one account. State is ready,
// spent, waiting, cooling, needs_sign_in, needs_verification or disabled.
type AccountGroupStatus struct {
	Group     string    `json:"group"`
	State     string    `json:"state"`
	Active    bool      `json:"active,omitempty"`
	HeldUntil time.Time `json:"held_until,omitzero"`
	Stop      string    `json:"stop,omitempty"`
	// NextReset is the soonest reset the pool knows ahead (NextReset).
	NextReset time.Time `json:"next_reset,omitzero"`
	// Slot is this account's next weekly start slot in the stagger plan, and
	// SlotHoldUntil is set while the account is held waiting for its slot.
	Slot          time.Time `json:"slot,omitzero"`
	SlotHoldUntil time.Time `json:"slot_hold_until,omitzero"`
	// Priming reports an in-flight or failed priming job for this group.
	Priming *PrimeStatus `json:"priming,omitempty"`
	// Quota is agy's latest reading of the group, when there is one.
	Quota *QuotaView `json:"quota,omitempty"`
}

// PrimeStatus is a priming job's live or failed state for one account and
// group. State is "running", "retrying" or "failed".
type PrimeStatus struct {
	State       string    `json:"state"`
	Attempts    int       `json:"attempts,omitempty"`
	MaxRetries  int       `json:"max_retries,omitempty"`
	NextRetry   int       `json:"next_retry,omitempty"`
	NextRetryAt time.Time `json:"next_retry_at,omitzero"`
	At          time.Time `json:"at,omitzero"`
	Error       string    `json:"error,omitempty"`
}

// QuotaView is a reading as the page shows it. Stale says it is too old to
// hold or move anything; Low that it is below the threshold.
type QuotaView struct {
	Quota
	// Lowest is the window that binds.
	Lowest *Window `json:"lowest,omitempty"`
	Stale  bool    `json:"stale,omitempty"`
	Low    bool    `json:"low,omitempty"`
}

// View builds the status at now.
func View(cfg Config, st State, running map[string][]RunningJob, now time.Time) Status {
	status := Status{Now: now, Accounts: []AccountStatus{}, Groups: []GroupStatus{}, QuotaReadable: QuotaReadable(), QuotaLow: quotaLimits.low}
	if !status.QuotaReadable {
		status.QuotaNote = quotaUnreadable
	}
	plans := map[string]SlotPlan{}
	if status.QuotaReadable {
		for _, group := range Groups {
			plans[group] = PlanGroup(cfg, st, group, now)
		}
	}
	for _, account := range cfg.Accounts {
		state := st.account(account.Name)
		view := AccountStatus{
			Name: account.Name, Priority: account.Priority, Enabled: account.Enabled, Automatic: account.Automatic,
			SignIn: "signed_in", LastUsedAt: state.LastUsedAt, QuotaProbedAt: state.QuotaProbedAt, BankedResets: state.BankedResets, QuotaProbeDue: QuotaReadable() && probeDue(st, account.Name, Groups, now), Running: running[account.Name],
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
		if state.cooling(now) {
			view.CooldownUntil, view.CooldownReason = state.CooldownUntil, state.CooldownReason
		}
		for _, group := range Groups {
			groupState := state.Groups[group]
			entry := AccountGroupStatus{Group: group, State: "ready", Active: st.Active[group] == account.Name}
			entry.NextReset, _ = NextReset(groupState.Resets, now)
			if state.held(group, now) {
				entry.HeldUntil, entry.Stop = state.holdUntil(group, now), state.holdReason(group, now)
			}
			var slotHold time.Time
			if status.QuotaReadable {
				if slot, ok := plans[group].slotFor(account.Name); ok {
					entry.Slot = slot.NextSlot
					slotHold = slot.HeldUntil
					entry.SlotHoldUntil = slotHold
				}
			}
			if p := groupState.Prime; p != nil {
				switch {
				case p.inFlight(now):
					entry.Priming = &PrimeStatus{State: "running", Attempts: p.Failures + 1, MaxRetries: len(primeLimits.retryDelays), At: now}
				case p.exhaustedFor(cfg, st, account.Name, group, now):
					entry.Priming = &PrimeStatus{State: "failed", Attempts: p.Failures, MaxRetries: len(primeLimits.retryDelays), At: p.FailedAt, Error: p.Error}
				default:
					if retryNum, retryAt, ok := p.nextRetry(cfg, st, account.Name, group, now); ok {
						entry.Priming = &PrimeStatus{
							State:       "retrying",
							Attempts:    p.Failures,
							MaxRetries:  len(primeLimits.retryDelays),
							NextRetry:   retryNum,
							NextRetryAt: retryAt,
							At:          p.FailedAt,
							Error:       p.Error,
						}
					}
				}
			}
			// A reading with no limits is one an older peeragent wrote: it
			// says nothing here.
			if q := groupState.Quota; q != nil && len(q.Windows) > 0 {
				_, counts := state.reading(group, now)
				view := QuotaView{Quota: *q, Stale: !counts, Low: state.low(group, now)}
				// A window that has refilled since says nothing now.
				view.Windows = q.live(now)
				if low, ok := q.Lowest(now); ok {
					view.Lowest = &low
				}
				entry.Quota = &view
			}
			switch {
			case !account.Enabled:
				entry.State = "disabled"
			case state.held(group, now):
				entry.State = "spent"
			case state.NeedsVerification != nil:
				entry.State = "needs_verification"
			case !state.NeedsSignIn.IsZero():
				entry.State = "needs_sign_in"
			case state.cooling(now):
				entry.State = "cooling"
			case !slotHold.IsZero():
				entry.State = "waiting"
			}
			view.Groups = append(view.Groups, entry)
		}
		status.Accounts = append(status.Accounts, view)
	}
	for i, group := range Groups {
		summary := GroupStatus{Group: group, Label: GroupLabel(group), Models: GroupModels[group], Active: st.Active[group]}
		var waiting []Account
		for j, account := range cfg.Accounts {
			if !account.Enabled || !account.Automatic {
				continue
			}
			switch status.Accounts[j].Groups[i].State {
			case "ready":
				summary.Ready++
			case "spent":
				summary.Spent++
				waiting = append(waiting, account)
			case "waiting":
				summary.Waiting++
				waiting = append(waiting, account)
			case "cooling":
				summary.Cooling++
				waiting = append(waiting, account)
			default:
				summary.SignIn++
			}
		}
		if summary.Ready == 0 && len(waiting) > 0 {
			summary.FirstBack, _ = firstBack(cfg, st, waiting, group, now, true)
		}
		if status.QuotaReadable {
			if next := plans[group].NextPrime; next != nil {
				np := &NextPrimeStatus{
					Account: next.Account,
					At:      next.NextSlot,
					Due:     next.DueNow,
				}
				if p := st.account(next.Account).Groups[group].Prime; p.inFlight(now) {
					np.Running = true
				}
				summary.NextPrime = np
			}
		}
		status.Groups = append(status.Groups, summary)
	}
	return status
}
