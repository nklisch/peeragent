package claudepool

import (
	"errors"
	"time"

	"github.com/nklisch/peeragent/internal/accountpool"
)

type Account struct {
	accountpool.AccountStatus
	Limits map[string]int `json:"limits"`
}

type View struct {
	Accounts []Account         `json:"accounts"`
	Routes   map[string]string `json:"routes"`
}

func (a Account) available(family string, pinned bool) bool {
	if !a.Enabled || (!pinned && !a.Automatic) {
		return false
	}
	q := a.Groups[0].Quota
	if q == nil || q.Stale || len(q.Windows) == 0 {
		return false
	}
	for _, w := range q.Windows {
		if model(w.Window) && family != w.Window {
			continue
		}
		if w.Fraction <= 0 || (!pinned && w.Fraction <= float64(100-a.Limits[w.Window])/100+1e-9) {
			return false
		}
	}
	return true
}

func (a Account) reset(family string) time.Time {
	var weekly time.Time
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
	v := View{Accounts: []Account{}, Routes: map[string]string{}}
	for _, acc := range cfg.Accounts {
		if !valid(acc.Name) {
			continue
		}
		state := st.Account(acc.Name)
		t := accountpool.ResolveThresholds(spec, acc)
		limits := map[string]int{"5h": t.Stop5h, "weekly": t.StopWeekly}
		g := accountpool.AccountGroupStatus{Group: general, State: "unknown"}
		a := Account{AccountStatus: accountpool.AccountStatus{
			Name: acc.Name, Priority: acc.Priority, Automatic: acc.Automatic, Enabled: acc.Enabled,
			SignIn: "signed_in", Thresholds: t, QuotaProbeDue: now.Sub(state.QuotaProbedAt) >= interval,
		}, Limits: limits}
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
		switch {
		case !acc.Enabled:
			a.Groups[0].State = "disabled"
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
	return v
}

// Snapshot previews routing in this pool only. No Claude session is
// launched or redirected. Persist only distinct model choices.
func (s Store) Snapshot(now time.Time) (View, error) {
	cfg, st, err := s.Load()
	if err != nil {
		return View{}, err
	}
	return snapshot(cfg, st, now), nil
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
