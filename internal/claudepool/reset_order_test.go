package claudepool

import (
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/nklisch/peeragent/internal/accountpool"
)

func TestSavedResetsCountASubscriptionOnceBestFirst(t *testing.T) {
	now := time.Now().UTC()
	row := func(name string, used float64, refill time.Duration, read time.Time, resets ...SavedReset) Account {
		q := &accountpool.QuotaView{Quota: accountpool.Quota{ReadAt: now, Windows: []accountpool.Window{
			{Window: "weekly", Fraction: 1 - used/100, ResetAt: now.Add(refill)}, {Window: "fable", Fraction: .8, ResetAt: now.Add(refill)}}}}
		a := Account{AccountStatus: accountpool.AccountStatus{Name: name, Enabled: true, Groups: []accountpool.AccountGroupStatus{{Quota: q}}}}
		if !read.IsZero() {
			a.SavedResets = &SavedResets{ReadAt: read, Resets: resets}
		}
		return a
	}
	full := SavedReset{Left: 1, Clears: []string{"seven_day", "seven_day_overage_included"}, ExpiresAt: now.Add(50 * time.Hour)}
	fable := SavedReset{Left: 1, Clears: []string{"seven_day_overage_included"}, ExpiresAt: now.Add(1800 * time.Hour)}
	stale := row("stale", 100, 90*time.Hour, now, full)
	stale.Groups[0].Quota.Stale = true
	v := View{Accounts: []Account{
		row("light", 68, 109*time.Hour, now, full, fable),
		row("soon", 100, 28*time.Hour, now, full),
		row("twin-old", 100, 82*time.Hour, now.Add(-time.Hour), full, full),
		row("twin-new", 100, 82*time.Hour, now, full),
		row("long", 100, 78*time.Hour, now, full),
		stale,
		row("unread", 100, 80*time.Hour, time.Time{}),
		row("none", 100, 80*time.Hour, now),
	}}
	v.summarize(func(name string) string {
		if name == "twin-old" || name == "twin-new" {
			return "one subscription"
		}
		return ""
	}, now)
	var order []string
	for _, c := range v.Saved.Order {
		order = append(order, c.Name+" "+c.Advice+" "+c.Window)
	}
	want := []string{"twin-new now weekly", "long now weekly", "soon now weekly", "light wait weekly", "light wait fable", "stale unknown "}
	if !slices.Equal(order, want) {
		t.Fatalf("%q", order)
	}
	if v.Saved.Total != 6 || v.Saved.Accounts != 5 || !slices.Equal(v.Saved.Unread, []string{"unread"}) {
		t.Fatalf("%+v", v.Saved)
	}
	if !slices.Equal(v.Accounts[2].SameAs, []string{"twin-new"}) || !slices.Equal(v.Accounts[3].SameAs, []string{"twin-old"}) || v.Accounts[0].SameAs != nil {
		t.Fatal("rows of one subscription must name each other")
	}
	// Part of a week is worth taking when the reset is about to be lost.
	late := v.Accounts[0].choice(0, now.Add(45*time.Hour))
	if late.Advice != ResetNow || late.Used != 68 {
		t.Fatalf("%+v", late)
	}
}

func TestSpentResetReleasesTheHoldItRefilled(t *testing.T) {
	s := Store{accountpool.Store{Root: filepath.Join(t.TempDir(), "pool"), Spec: spec}}
	now := time.Now().UTC().Truncate(time.Second)
	refill := now.Add(78 * time.Hour)
	must(t, s.Update(now, func(cfg *accountpool.Config, st *accountpool.State) ([]accountpool.Event, error) {
		st.Accounts = map[string]accountpool.AccountState{}
		for _, name := range []string{"spent", "refilled", "other"} {
			cfg.Accounts = append(cfg.Accounts, accountpool.Account{Name: name, Enabled: true, Automatic: true})
			until := refill
			if name == "other" {
				until = now.Add(time.Hour) // not the week's own deadline
			}
			st.Accounts[name] = accountpool.AccountState{Groups: map[string]accountpool.GroupState{general: {HeldUntil: until, Stop: "provider"}}}
		}
		return nil, nil
	}))
	for name, left := range map[string]float64{"spent": .02, "refilled": 1, "other": 1} {
		must(t, s.KeepReadings(name, accountpool.Readings{Groups: map[string]accountpool.GroupQuota{general: {Windows: []accountpool.Window{
			{ID: "weekly", Window: "weekly", Fraction: left, ResetAt: refill}}}}}, "probe", now))
	}
	v, err := s.Snapshot(now)
	must(t, err)
	must(t, s.ReleaseRefilled(v, now))
	v, err = s.Snapshot(now)
	must(t, err)
	for i, held := range []bool{true, false, true} {
		if a := v.Accounts[i]; a.Holds[general].IsZero() == held || (a.Groups[0].State == "ready") == held {
			t.Fatalf("%s: %v %s", a.Name, a.Holds, a.Groups[0].State)
		}
	}
}
