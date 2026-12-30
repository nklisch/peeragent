package claudepool

import (
	"errors"
	"os"
	"slices"
	"strconv"
	"time"

	"github.com/nklisch/peeragent/internal/accountpool"
	"github.com/nklisch/peeragent/internal/jobs"
)

type Account struct {
	accountpool.AccountStatus
	Canceled  bool                 `json:"canceled,omitempty"`
	Limits    map[string]int       `json:"limits"`
	Holds     map[string]time.Time `json:"holds,omitempty"`
	HoldAt    map[string]time.Time `json:"hold_at,omitempty"`
	FreeSince map[string]time.Time `json:"free_since,omitempty"`
	SkipShort bool                 `json:"skip_short,omitempty"`
	Subagents bool                 `json:"subagents,omitempty"`
	// SavedResets is filled by AddSavedResets; nil means nothing noted.
	SavedResets *SavedResets `json:"saved_resets,omitempty"`
	// SameAs names the other rows signed in to this subscription.
	SameAs []string `json:"same_as,omitempty"`
	source string
}

type View struct {
	Traffic   *Traffic                 `json:"traffic,omitempty"`
	Split     accountpool.ClaudeSplit  `json:"split"`
	Compress  bool                     `json:"compress"`
	Members   map[string][]string      `json:"members,omitempty"`
	Recent    map[string]int           `json:"recent,omitempty"`
	Orders    []accountpool.SpendOrder `json:"orders"`
	FirstBack map[string]time.Time     `json:"first_back,omitempty"`
	Gateway   bool                     `json:"gateway"`
	Accounts  []Account                `json:"accounts"`
	Routes    map[string]string        `json:"routes"`
	Served    map[string]string        `json:"served,omitempty"`
	// Saved is filled by AddSavedResets.
	Saved *SavedSummary `json:"saved,omitempty"`
}

// blocked reports whether a limit applies and when it clears, if known.
// Explicit pins bypass soft limits, never a provider hold or invalid login.
func (a Account) blocked(family string, pinned bool) (bool, time.Time) {
	until := a.CooldownUntil
	later := func(t time.Time) {
		if t.After(until) {
			until = t
		}
	}
	later(a.Holds[general])
	later(a.Holds[family])
	q := a.Groups[0].Quota
	if q != nil {
		for _, w := range q.Windows {
			if model(w.Window) && family != w.Window {
				continue
			}
			if a.room(w, pinned) <= 1e-9 {
				if w.ResetAt.IsZero() {
					return true, time.Time{}
				}
				later(w.ResetAt)
			}
		}
	}
	return !until.IsZero(), until
}

func (a Account) available(family string, pinned bool) bool {
	if !a.Enabled || a.SignIn != "signed_in" {
		return false
	}
	blocked, _ := a.blocked(family, pinned)
	q := a.Groups[0].Quota
	return !blocked && (pinned || a.Automatic && q != nil && len(q.Windows) > 0)
}

func (a Account) refusalHeldFor(family string) (held bool, heldAt, freeSince, until time.Time) {
	key := ""
	if t := a.Holds[general]; !t.IsZero() {
		key, until = general, t
	}
	if t := a.Holds[family]; t.After(until) {
		key, until = family, t
	}
	if until.IsZero() {
		return false, time.Time{}, time.Time{}, time.Time{}
	}
	q := a.Groups[0].Quota
	if q == nil || len(q.Windows) == 0 {
		return false, time.Time{}, time.Time{}, time.Time{}
	}
	sawApplicable := false
	for _, w := range q.Windows {
		if model(w.Window) && family != w.Window {
			continue
		}
		sawApplicable = true
		if a.room(w, false) <= 1e-9 {
			return false, time.Time{}, time.Time{}, time.Time{}
		}
	}
	if !sawApplicable {
		return false, time.Time{}, time.Time{}, time.Time{}
	}
	heldAt = a.HoldAt[key]
	freeSince = a.FreeSince[key]
	if freeSince.IsZero() && (heldAt.IsZero() || q.ReadAt.After(heldAt)) {
		freeSince = q.ReadAt
	}
	return true, heldAt, freeSince, until
}

func (a Account) atSoftLimit(family string) bool {
	if !a.Holds[general].IsZero() || !a.Holds[family].IsZero() || !a.CooldownUntil.IsZero() {
		return false
	}
	q := a.Groups[0].Quota
	if q == nil || len(q.Windows) == 0 {
		return false
	}
	hitLimit := false
	for _, w := range q.Windows {
		if model(w.Window) && family != w.Window {
			continue
		}
		if w.Fraction <= 0 {
			return false
		}
		if a.room(w, false) <= 1e-9 {
			hitLimit = true
		}
	}
	return hitLimit
}

func (a Account) unavailable(family string, now time.Time) accountpool.Place {
	blocked, until := a.blocked(family, false)
	if a.Enabled && a.Automatic && a.SignIn == "signed_in" {
		if refusalHeld, heldAt, freeSince, holdUntil := a.refusalHeldFor(family); refusalHeld && a.CooldownUntil.IsZero() {
			return accountpool.Place{
				Name:   a.Name,
				State:  "held",
				Reason: accountpool.RefusalHoldSummary(heldAt, freeSince, holdUntil, now),
				At:     holdUntil,
			}
		}
		if a.atSoftLimit(family) {
			reason := "limit reached"
			if !until.IsZero() {
				reason = "limit reached until"
				if a.available(general, false) {
					reason = family + " limit until"
				}
			}
			return accountpool.Place{Name: a.Name, State: "at_limit", Reason: reason, At: until}
		}
	}
	p := accountpool.Unavailable(a.AccountStatus, "spent", until)
	if blocked && p.State == "unknown" {
		p.State, p.Reason = "spent", "limit reached"
	} else if p.State == "spent" && a.available(general, false) {
		p.Reason = family + " limit until"
	}
	return p
}

func (a Account) reset(family string) time.Time {
	var weekly time.Time
	q := a.Groups[0].Quota
	if q == nil {
		return weekly
	}
	for _, w := range q.Windows {
		if w.Window == family && w.HasFixedReset(q.ReadAt) {
			return w.ResetAt
		}
		if w.Window == "weekly" && w.HasFixedReset(q.ReadAt) {
			weekly = w.ResetAt
		}
	}
	return weekly
}

// When rotating, prefer a subscription that has already spent its Fable
// week, preserving shared capacity for Fable on the others.
func preferAccount(a, b Account, family string) (bool, string) {
	if family != "fable" && a.available("fable", false) != b.available("fable", false) {
		return !a.available("fable", false), "preserves Fable"
	}
	x, y := a.reset(family), b.reset(family)
	if !x.Equal(y) {
		return !x.IsZero() && (y.IsZero() || x.Before(y)), "resets soonest"
	}
	if a.Priority != b.Priority {
		return a.Priority < b.Priority, "higher priority"
	}
	return false, "tied by position"
}

// Choose keeps each split model on its account while it has room. Only
// when choosing afresh does the earliest model week (else week) win.
func (v View) Choose(family, preferred, pin string) string {
	var best *Account
	for i := range v.Accounts {
		a := &v.Accounts[i]
		if pin != "" && a.Name != pin || !a.available(family, pin != "") {
			continue
		}
		if a.Name == preferred {
			return a.Name
		}
		if best == nil {
			best = a
			continue
		}
		if better, _ := preferAccount(*a, *best, family); better {
			best = a
		}
	}
	if best == nil {
		return ""
	}
	return best.Name
}

func snapshot(cfg accountpool.Config, st accountpool.State, now time.Time) View {
	v := View{Accounts: []Account{}, Routes: map[string]string{}, Served: map[string]string{}}
	for _, acc := range cfg.Accounts {
		if !valid(acc.Name) {
			continue
		}
		state := st.Account(acc.Name)
		for family := range state.ServedAt {
			if (family == general || model(family)) && state.ServedAt[family].After(st.Account(v.Served[family]).ServedAt[family]) {
				v.Served[family] = acc.Name
			}
		}
		t := accountpool.ResolveThresholds(spec, acc)
		limits := map[string]int{"5h": t.Stop5h, "weekly": t.StopWeekly}
		g := accountpool.AccountGroupStatus{Group: general, State: "unknown"}
		a := Account{AccountStatus: accountpool.AccountStatus{
			Name: acc.Name, Priority: acc.Priority, Automatic: acc.Automatic, Enabled: acc.Enabled,
			SignIn: "signed_in", Thresholds: t, QuotaProbeDue: now.Sub(state.QuotaProbedAt) >= interval,
			LastUsedAt: state.LastUsedAt,
		}, Limits: limits, Holds: map[string]time.Time{}, HoldAt: map[string]time.Time{}, FreeSince: map[string]time.Time{}}
		if acc.Claude != nil {
			a.source = acc.Claude.Source
			a.Canceled = acc.Claude.Canceled
			a.Subagents = acc.Claude.Subagents
			a.SkipShort = acc.Claude.SkipShort
		}
		if state.SignInBlocked() {
			a.SignIn = "needs_sign_in"
			a.SignInSince = state.NeedsSignIn
		}
		if state.Cooling(now) {
			a.CooldownUntil = state.CooldownUntil
			a.CooldownReason = state.CooldownReason
			a.QuotaProbeDue = false
		}
		if state.UsageWaiting(now) {
			a.UsageRetryAt = state.UsageRetryAt
			a.QuotaProbeDue = false
		}
		if !state.Probing(now).IsZero() {
			a.QuotaProbeDue = false
		}
		for key, group := range state.Groups {
			if group.HeldUntil.After(now) {
				a.Holds[key] = group.HeldUntil
				if !group.HeldAt.IsZero() {
					a.HoldAt[key] = group.HeldAt
				}
				if !group.FreeSince.IsZero() {
					a.FreeSince[key] = group.FreeSince
				}
			}
		}
		g.HeldUntil = a.Holds[general]
		g.HeldAt = a.HoldAt[general]
		g.FreeSince = a.FreeSince[general]
		if q := state.Groups[general].Quota; q != nil {
			g.Quota = &accountpool.QuotaView{Quota: *q, Stale: now.Sub(q.ReadAt) > 2*interval}
			g.Quota.Windows = q.Live(now)
			for _, w := range g.Quota.Windows {
				if _, ok := limits[w.Window]; !ok {
					limits[w.Window] = t.StopWeekly
				}
				if limit, ok := acc.WindowLimits[w.Window]; ok {
					limits[w.Window] = limit
				}
			}
		}
		a.Groups = []accountpool.AccountGroupStatus{g}
		if refusalHeld, heldAt, freeSince, _ := a.refusalHeldFor(general); refusalHeld {
			a.Groups[0].HeldAt = heldAt
			a.Groups[0].FreeSince = freeSince
			a.Groups[0].RefusalHeld = true
		}
		switch {
		case !acc.Enabled:
			a.Groups[0].State = "disabled"
		case state.SignInBlocked():
			a.Groups[0].State = "needs_sign_in"
		case state.Cooling(now):
			a.Groups[0].State = "cooling"
		case !g.HeldUntil.IsZero():
			a.Groups[0].State = "waiting"
		case !acc.Automatic:
			a.Groups[0].State = "manual"
		case a.available(general, false):
			a.Groups[0].State = "ready"
		case g.Quota != nil && len(g.Quota.Windows) > 0:
			if a.atSoftLimit(general) {
				a.Groups[0].State = "at_limit"
			} else {
				a.Groups[0].State = "spent"
			}
		}
		v.Accounts = append(v.Accounts, a)
	}
	current := v.Choose(general, st.Active[general], "")
	v.Routes[general] = current
	for _, key := range []string{"fable", "sonnet", "opus", "haiku"} {
		preferred := st.Active[key]
		if preferred == "" && key != "fable" {
			preferred = current
		}
		v.Routes[key] = v.Choose(key, preferred, "")
	}
	v.FirstBack = make(map[string]time.Time)
	for family := range v.Routes {
		v.firstBack(family, v.Accounts, now)
	}
	return v
}

func (v View) firstBack(family string, accounts []Account, now time.Time) {
	delete(v.FirstBack, family)
	var result accountpool.PoolReturn
	for _, a := range accounts {
		if !a.Enabled || !a.Automatic || a.SignIn != "signed_in" {
			continue
		}
		_, until := a.blocked(family, false)
		if until.After(now) || a.available(family, false) {
			result.Include(a.Name, until, now)
		}
	}
	if result.Account != "" {
		v.FirstBack[family] = result.At
	}
}

// Reuse the gateway's sticky route and failover selection, including its
// preference for preserving Fable capacity on other subscriptions.
func (v View) spendOrder(family string, now time.Time) accountpool.SpendOrder {
	order := accountpool.SpendOrder{Group: family}
	remaining := v
	remaining.Accounts = slices.Clone(v.Accounts)
	for {
		name := remaining.Choose(family, v.Routes[family], "")
		if name == "" {
			break
		}
		i := slices.IndexFunc(remaining.Accounts, func(a Account) bool { return a.Name == name })
		remaining.Accounts = slices.Delete(remaining.Accounts, i, i+1)
		order.Entries = append(order.Entries, accountpool.Place{
			Name:   name,
			State:  "ready",
			Reason: accountpool.NextJobReason(len(order.Entries)),
		})
	}
	var rest []accountpool.Place
	for _, a := range remaining.Accounts {
		rest = append(rest, a.unavailable(family, now))
	}
	order.Finish(rest)
	return order
}

// Snapshot reports the same next-turn choices the listener uses. A running
// process owns the listener independently of the page service.
func (s Store) Snapshot(now time.Time) (View, error) {
	cfg, st, err := s.Load()
	if err != nil {
		return View{}, err
	}
	v := snapshot(cfg, st, now)
	v.Split, v.Compress = cfg.ClaudeSplit, cfg.ClaudeCompress
	var ranked []Account
	if v.Split.Enabled {
		ranked = s.splitAccounts(v.Accounts, v.Split.Top)
		v.Members = map[string][]string{}
		v.Recent = recentLoad(st.ClaudeSessions, now)
	}
	for _, family := range []string{general, "opus", "sonnet", "haiku", "fable"} {
		if v.Split.Enabled && family != "fable" {
			v.firstBack(family, ranked, now)
			members := s.splitMembers(ranked, family, v.Split, nil)
			for _, a := range members {
				v.Members[family] = append(v.Members[family], a.Name)
			}
			v.Routes[family] = splitChoice(members, family, v.Recent)
			v.Orders = append(v.Orders, v.splitOrder(ranked, family, now))
		} else {
			v.Orders = append(v.Orders, v.spendOrder(family, now))
		}
	}
	if data, err := os.ReadFile(s.Path("gateway.pid")); err == nil {
		pid, _ := strconv.Atoi(string(data))
		v.Gateway = jobs.ProcessExists(pid)
		if v.Gateway {
			v.Traffic = s.traffic(pid)
		}
	}
	return v, nil
}

func remember(st *accountpool.State, v View) {
	st.Active = map[string]string{general: v.Routes[general]}
	for key, name := range v.Routes {
		if name != "" && (key == "fable" || name != v.Routes[general]) {
			st.Active[key] = name
		}
	}
}

func (s Store) TakeOver(name, key string) error {
	if key != general && key != "fable" {
		return errors.New("unknown route")
	}
	now := time.Now().UTC()
	return s.Update(now, func(cfg *accountpool.Config, st *accountpool.State) ([]accountpool.Event, error) {
		if key == general && cfg.ClaudeSplit.Enabled {
			return nil, errors.New("turn off split mode to choose one general account")
		}
		v := snapshot(*cfg, *st, now)
		if name == "" || v.Choose(key, name, "") != name {
			return nil, errors.New("account unavailable for that route")
		}
		v.Routes[key] = name
		if key == general {
			for _, family := range []string{"opus", "sonnet", "haiku"} {
				v.Routes[family] = v.Choose(family, name, "")
			}
		}
		remember(st, v)
		return nil, nil
	})
}
