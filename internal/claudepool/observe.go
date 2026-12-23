package claudepool

import (
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nklisch/peeragent/internal/accountpool"
)

// A full window with a known deadline stays spent across partial reads.
// Only a newer reading of that window or its own reset can reopen it.
func expiredSample(w accountpool.Window, now time.Time) bool {
	return !w.ReadAt.IsZero() && now.Sub(w.ReadAt) > 2*interval && (w.Fraction > 0 || !w.ResetAt.After(now))
}

// A Messages reply may have just one shared window. Never erase a model
// week on that account or give an old sample a new timestamp.
func recordWindows(st *accountpool.State, name string, windows []accountpool.Window, source string, at time.Time) {
	if len(windows) == 0 {
		return
	}
	old := st.Account(name).Groups[general].Quota
	when := at
	for i := range windows {
		windows[i].ReadAt = at
	}
	if old != nil {
		if old.ReadAt.After(when) {
			when = old.ReadAt
		}
		for _, w := range old.Live(when) {
			if w.ReadAt.IsZero() {
				w.ReadAt = old.ReadAt
			}
			if expiredSample(w, when) {
				continue
			}
			i := slices.IndexFunc(windows, func(x accountpool.Window) bool { return x.Window == w.Window })
			if i < 0 {
				windows = append(windows, w)
			} else if w.ReadAt.After(at) {
				windows[i] = w
			} else if windows[i].ResetAt.IsZero() {
				windows[i].ResetAt = w.ResetAt
			}
		}
	}
	*st = accountpool.ApplyQuota(spec, *st, name, accountpool.Readings{Groups: map[string]accountpool.GroupQuota{general: {Windows: windows}}}, source, when)
}

const unified = "Anthropic-Ratelimit-Unified-"

func resetAt(raw string) time.Time {
	if sec, err := strconv.ParseInt(raw, 10, 64); err == nil && sec > 0 && sec < 253402300800 {
		return time.Unix(sec, 0).UTC()
	}
	t, _ := time.Parse(time.RFC3339, raw)
	return t
}

func retryAfter(raw string, now time.Time) time.Duration {
	if t, err := http.ParseTime(raw); err == nil {
		return max(0, t.Sub(now))
	}
	if n, err := strconv.ParseFloat(raw, 64); err == nil && n > 0 {
		return time.Duration(math.Ceil(min(n, 315360000))) * time.Second
	}
	return 0
}

type observation struct {
	skip    bool
	status  int
	after   time.Duration
	holds   map[string]time.Time
	windows []accountpool.Window
}

func observe(status int, h http.Header, now time.Time, family string) observation {
	o := observation{status: status, after: retryAfter(h.Get("Retry-After"), now), holds: map[string]time.Time{}}
	for _, key := range []string{"5h", "7d", "7d-fable", "7d-opus", "7d-sonnet", "7d-haiku", ""} {
		prefix := unified
		if key != "" {
			prefix += key + "-"
		}
		window := strings.TrimPrefix(key, "7d-")
		if key == "7d" {
			window = "weekly"
		}
		reset := resetAt(h.Get(prefix + "reset"))
		if status == 429 && h.Get(prefix+"status") == "rejected" && (key != "" || len(o.holds) == 0) {
			scope := general
			if key == "" && family == "fable" {
				// An aggregate rejection alone does not establish a shared stop.
				scope = family
			} else if model(window) {
				scope = window
			}
			if !reset.After(now) {
				reset = resetAt(h.Get(unified + "reset"))
			}
			if !reset.After(now) {
				reset = now.Add(max(o.after, interval))
			}
			if t := now.Add(o.after); t.After(reset) {
				reset = t
			}
			if reset.After(o.holds[scope]) {
				o.holds[scope] = reset
			}
		}
		used, err := strconv.ParseFloat(h.Get(prefix+"utilization"), 64)
		if status >= 200 && status < 300 && key != "" && err == nil && used >= 0 && used <= 1 {
			o.windows = append(o.windows, accountpool.Window{ID: window, Window: window, Fraction: 1 - used, ResetAt: reset})
		}
	}
	return o
}

func (o observation) transient() bool {
	switch o.status {
	case 429:
		return len(o.holds) == 0
	case 500, 502, 503, 504, 529:
		return true
	}
	return false
}

func (o observation) failover() bool {
	return o.status == 401 || o.status == 403 || o.status == 429 || o.transient()
}

// Record the provider decision at headers. Commit affinity only after the
// complete reply, and only if no other turn or manual takeover moved it.
func (s Store) record(name string, o observation, now time.Time) error {
	return s.Update(now, func(c *accountpool.Config, st *accountpool.State) ([]accountpool.Event, error) {
		if !c.Has(name) {
			return nil, nil
		}
		*st = st.Clone()
		a := st.Account(name)
		switch {
		case o.status == 401:
			a.NeedsSignIn = now
		case len(o.holds) > 0:
			for key, t := range o.holds {
				g := a.Groups[key]
				if t.After(g.HeldUntil) {
					g.HeldUntil = t
					g.Stop = "provider"
				}
				a.Groups[key] = g
			}
		case o.failover():
			a.Streak = min(a.Streak+1, 7)
			wait := o.after
			if wait > 0 {
				a.Streak = 0
			} else {
				wait = min(30*time.Minute, 30*time.Second<<(a.Streak-1))
			}
			if t := now.Add(wait); t.After(a.CooldownUntil) {
				a.CooldownUntil = t
			}
			a.CooldownReason = "provider"
			if o.status == 403 {
				a.CooldownReason = "permission"
			}
		case o.status >= 200 && o.status < 300:
			a.LastUsedAt = now
			a.Streak = 0
		}
		st.Accounts[name] = a
		recordWindows(st, name, o.windows, accountpool.QuotaFromJob, now)
		return nil, nil
	})
}

func (s Store) commit(name, family string, previous map[string]string, automatic bool, session string, started time.Time) error {
	now := time.Now().UTC()
	return s.Update(now, func(cfg *accountpool.Config, st *accountpool.State) ([]accountpool.Event, error) {
		if !cfg.Has(name) {
			return nil, nil
		}
		*st = st.Clone()
		a := st.Account(name)
		if a.ServedAt == nil {
			a.ServedAt = map[string]time.Time{}
		}
		a.ServedAt[family] = now
		st.Accounts[name] = a
		if session != "" && cfg.ClaudeSplit.Enabled {
			saveSession(st, session, accountpool.ClaudeSession{Account: name, Family: family, Seen: started})
		}
		if !automatic || family != "fable" && st.Active[general] != previous[general] || st.Active[family] != previous[family] {
			return nil, nil
		}
		v := snapshot(*cfg, *st, now)
		if v.Choose(family, name, "") != name {
			return nil, nil
		}
		if family == "fable" || v.Routes[general] != name {
			st.Active[family] = name
		} else {
			st.Active[general] = name
			for key, n := range st.Active {
				if key != general && key != "fable" && n == name {
					delete(st.Active, key)
				}
			}
		}
		return nil, nil
	})
}
