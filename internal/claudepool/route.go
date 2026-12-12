package claudepool

import (
	"errors"
	"os"
	"strconv"
	"time"

	"github.com/nklisch/peeragent/internal/accountpool"
	"github.com/nklisch/peeragent/internal/jobs"
)

type Account struct {
	accountpool.AccountStatus
	Limits    map[string]int       `json:"limits"`
	Holds     map[string]time.Time `json:"holds,omitempty"`
	SkipShort bool                 `json:"skip_short,omitempty"`
	Subagents bool                 `json:"subagents,omitempty"`
	source    string
}

type View struct {
	FirstBack map[string]time.Time `json:"first_back,omitempty"`
	Gateway   bool                 `json:"gateway"`
	Accounts  []Account            `json:"accounts"`
	Routes    map[string]string    `json:"routes"`
	Served    map[string]string    `json:"served,omitempty"`
}

// blockedUntil returns the last applicable deadline on this account.
// Explicit pins bypass soft limits, never a provider hold or invalid login.
func (a Account) blockedUntil(family string, pinned bool) time.Time {
	until := a.CooldownUntil
	later := func(t time.Time) {
		if t.After(until) {
			until = t
		}
	}
	later(a.Holds[general])
	later(a.Holds[family])
	q := a.Groups[0].Quota
	if q != nil && !q.Stale && !pinned {
		for _, w := range q.Windows {
			if model(w.Window) && family != w.Window || w.Window == "5h" && a.SkipShort {
				continue
			}
			if w.Fraction <= float64(100-a.Limits[w.Window])/100+1e-9 {
				reset := w.ResetAt
				if reset.IsZero() {
					reset = q.ReadAt.Add(2 * interval)
				}
				later(reset)
			}
		}
	}
	return until
}

func (a Account) available(family string, pinned bool) bool {
	if !a.Enabled || a.SignIn != "signed_in" || !a.blockedUntil(family, pinned).IsZero() {
		return false
	}
	q := a.Groups[0].Quota
	return pinned || a.Automatic && q != nil && !q.Stale && len(q.Windows) > 0
}

func (a Account) reset(family string) time.Time {
	var weekly time.Time
	if a.Groups[0].Quota == nil {
		return weekly
	}
	for _, w := range a.Groups[0].Quota.Windows {
		if w.Window == family && !w.ResetAt.IsZero() {
			return w.ResetAt
		}
		if w.Window == "weekly" {
			weekly = w.ResetAt
		}
	}
	return weekly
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
		// On rotation, put other work on a subscription that has already
		// spent its Fable week, preserving shared capacity for Fable.
		if family != "fable" && pin == "" {
			if a.available("fable", false) != best.available("fable", false) {
				if !a.available("fable", false) {
					best = a
				}
				continue
			}
		}
		x, y := a.reset(family), best.reset(family)
		if !x.IsZero() && (y.IsZero() || x.Before(y)) || x.Equal(y) && a.Priority < best.Priority {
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
		}, Limits: limits, Holds: map[string]time.Time{}}
		if acc.Claude != nil {
			a.source = acc.Claude.Source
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
		for key, group := range state.Groups {
			if group.HeldUntil.After(now) {
				a.Holds[key] = group.HeldUntil
			}
		}
		g.HeldUntil = a.Holds[general]
		if q := state.Groups[general].Quota; q != nil {
			g.Quota = &accountpool.QuotaView{Quota: *q, Stale: now.Sub(q.ReadAt) > 2*interval}
			g.Quota.Windows = nil
			for _, w := range q.Live(now) {
				if !w.ReadAt.IsZero() && now.Sub(w.ReadAt) > 2*interval && !g.Quota.Stale {
					continue
				}
				g.Quota.Windows = append(g.Quota.Windows, w)
				if _, ok := limits[w.Window]; !ok {
					limits[w.Window] = t.StopWeekly
				}
				if limit, ok := acc.WindowLimits[w.Window]; ok {
					limits[w.Window] = limit
				}
			}
		}
		a.Groups = []accountpool.AccountGroupStatus{g}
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
		case g.Quota != nil && !g.Quota.Stale && len(g.Quota.Windows) > 0:
			a.Groups[0].State = "spent"
		}
		v.Accounts = append(v.Accounts, a)
	}
	current := v.Choose(general, st.Active[general], "")
	v.Routes[general] = current
	for _, key := range []string{"fable", "sonnet", "opus", "haiku"} {
		preferred := st.Active[key]
		if preferred == "" {
			preferred = current
		}
		v.Routes[key] = v.Choose(key, preferred, "")
	}
	v.FirstBack = make(map[string]time.Time)
	for family := range v.Routes {
		var result accountpool.PoolReturn
		for _, a := range v.Accounts {
			if !a.Enabled || !a.Automatic || a.SignIn != "signed_in" {
				continue
			}
			until := a.blockedUntil(family, false)
			if until.After(now) || a.available(family, false) {
				result.Include(a.Name, until, now)
			}
		}
		if result.Account != "" {
			v.FirstBack[family] = result.At
		}
	}
	return v
}

// Snapshot reports the same next-turn choices the listener uses. A running
// process owns the listener independently of the page service.
func (s Store) Snapshot(now time.Time) (View, error) {
	cfg, st, err := s.Load()
	if err != nil {
		return View{}, err
	}
	v := snapshot(cfg, st, now)
	if data, err := os.ReadFile(s.Path("gateway.pid")); err == nil {
		pid, _ := strconv.Atoi(string(data))
		v.Gateway = jobs.ProcessExists(pid)
	}
	return v, nil
}

func remember(st *accountpool.State, v View) {
	st.Active = map[string]string{general: v.Routes[general]}
	for key, name := range v.Routes {
		if name != "" && name != v.Routes[general] {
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
