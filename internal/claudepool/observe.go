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

// A reply can omit windows. Keep each reading and its timestamp until
// that window resets or a newer reading replaces it.
func recordWindows(st *accountpool.State, name string, windows []accountpool.Window, source string, at time.Time) {
	if len(windows) == 0 {
		return
	}
	old := st.Account(name).Groups[general].Quota
	var prevReadAt time.Time
	if old != nil {
		prevReadAt = old.ReadAt
	}
	fresh := make(map[string]bool, len(windows))
	when := at
	for i := range windows {
		windows[i].ReadAt = at
		fresh[windows[i].Window] = true
	}
	if old != nil {
		if old.ReadAt.After(when) {
			when = old.ReadAt
		}
		for _, w := range old.Live(when) {
			if w.ReadAt.IsZero() {
				w.ReadAt = old.ReadAt
			}
			i := slices.IndexFunc(windows, func(x accountpool.Window) bool { return x.Window == w.Window })
			if i < 0 {
				windows = append(windows, w)
			} else if w.ReadAt.After(at) {
				windows[i] = w
				delete(fresh, w.Window)
			} else if windows[i].ResetAt.IsZero() {
				windows[i].ResetAt = w.ResetAt
			}
		}
	}
	*st = accountpool.ApplyQuota(spec, *st, name, accountpool.Readings{Groups: map[string]accountpool.GroupQuota{general: {Windows: windows}}}, source, when)
	if !prevReadAt.IsZero() && !at.After(prevReadAt) {
		return
	}
	acc := st.Account(name)
	q := acc.Groups[general].Quota
	if q == nil {
		return
	}
	changed := false
	for key, gs := range acc.Groups {
		if !at.Before(gs.HeldUntil) {
			continue
		}
		updated := accountpool.ApplyFreeReading(gs, at, claudeHasRoom(q, fresh, key, gs.HeldAt, at))
		if updated.HeldUntil != gs.HeldUntil || updated.FreeReads != gs.FreeReads || updated.FreeSince != gs.FreeSince {
			acc.Groups[key] = updated
			changed = true
		}
	}
	if changed {
		st.Accounts[name] = acc
	}
}

func claudeHasRoom(q *accountpool.Quota, fresh map[string]bool, key string, heldAt, at time.Time) bool {
	if q == nil {
		return false
	}
	live := q.Live(at)
	if len(live) == 0 {
		return false
	}
	sawFresh := false
	sawModel := !model(key)
	for _, w := range live {
		if model(w.Window) && w.Window != key {
			continue
		}
		if w.Fraction <= 0 {
			return false
		}
		readAt := w.ReadAt
		if readAt.IsZero() {
			readAt = q.ReadAt
		}
		if w.Window == key && model(key) {
			if fresh[key] && (heldAt.IsZero() || readAt.After(heldAt)) {
				sawModel = true
				sawFresh = true
			}
		} else if !model(w.Window) && fresh[w.Window] && (heldAt.IsZero() || readAt.After(heldAt)) {
			sawFresh = true
		}
	}
	return sawModel && sawFresh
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

// providerFault is an answer about the provider, not about the account that
// asked: every account would get it, so none is paused or passed over for it.
func (o observation) providerFault() bool { return o.status >= 500 }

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
	return o.status == 401 || o.status == 403 || o.status == 429
}

// Record the provider decision at headers. Commit affinity only after the
// complete reply, and only if no other turn or manual takeover moved it.
func (g *gateway) record(name string, o observation, now time.Time) error {
	save := func(op change) error { return g.update(now, op) }
	if o.status >= 200 && o.status < 300 && len(o.holds) == 0 {
		save = g.later // nothing here stops an account: the answer need not wait
	}
	return save(func(c *accountpool.Config, st *accountpool.State) {
		if !c.Has(name) {
			return
		}
		a := st.Account(name)
		switch {
		case o.status == 401:
			a.NeedsSignIn = now
		case len(o.holds) > 0:
			for key, t := range o.holds {
				g := a.Groups[key]
				if t.After(g.HeldUntil) || !now.Before(g.HeldUntil) {
					g.HeldUntil = t
					g.Stop = "provider"
				}
				g.HeldAt = now.UTC()
				g.FreeSince, g.FreeReads = time.Time{}, 0
				a.Groups[key] = g
			}
		case o.failover():
			// Requests failing together are one failure: only one that comes
			// after a pause has ended lengthens the next.
			if a.Cooling(now) && o.after == 0 {
				break
			}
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
	})
}

func (g *gateway) commit(name, family string, previous map[string]string, automatic bool, session string, started time.Time) error {
	now := time.Now().UTC()
	return g.later(func(cfg *accountpool.Config, st *accountpool.State) {
		if !cfg.Has(name) {
			return
		}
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
			return
		}
		v := snapshot(*cfg, *st, now)
		if v.Choose(family, name, "") != name {
			return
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
	})
}
