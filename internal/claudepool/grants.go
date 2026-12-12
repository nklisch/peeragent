package claudepool

import (
	"crypto/subtle"
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Existing terminals have either the shared local grant or a time-limited
// session grant. Neither is a provider credential. Keep them in place.
type grant struct {
	Profile string    `json:"profile_id"`
	Mode    string    `json:"mode"`
	Created time.Time `json:"created_at"`
}

func authorize(source string, r *http.Request) (grant, bool) {
	token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if token == "" || len(token) > 512 || r.Header.Get("Origin") != "" {
		return grant{}, false
	}
	raw, err := privateRead(filepath.Join(source, "placeholder_token"))
	if err == nil && subtle.ConstantTimeCompare([]byte(token), []byte(strings.TrimSpace(string(raw)))) == 1 {
		return grant{}, true
	}
	var sessions map[string]grant
	raw, err = privateRead(filepath.Join(source, "session_tokens.json"))
	if err != nil || json.Unmarshal(raw, &sessions) != nil {
		return grant{}, false
	}
	g, ok := sessions[token]
	age := time.Since(g.Created)
	return g, ok && age >= 0 && age < 30*24*time.Hour && (g.Profile != "" || g.Mode == "distribute")
}

type branch struct{ session, agent, family string }
type assignment struct {
	name    string
	touched time.Time
}
type branches struct {
	mu   sync.Mutex
	pins map[branch]assignment
}

// Distributed sessions name a branch with the session and agent IDs.
// Count only recent branches, keeping strict profile pins out of the map.
func (b *branches) choose(v View, key branch, now time.Time, turn bool) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.pins == nil {
		b.pins = map[branch]assignment{}
	}
	load := map[string]int{}
	var oldest branch
	for k, p := range b.pins {
		if now.Sub(p.touched) > time.Hour {
			delete(b.pins, k)
			continue
		}
		if oldest.session == "" || p.touched.Before(b.pins[oldest].touched) {
			oldest = k
		}
		load[p.name]++
	}
	if p, ok := b.pins[key]; ok && v.Choose(key.family, p.name, "") == p.name {
		b.pins[key] = assignment{p.name, now}
		return p.name
	}
	if !turn {
		return v.Choose(key.family, v.Routes[key.family], "")
	}
	candidates := View{}
	fewest := len(b.pins) + 1
	for _, a := range v.Accounts {
		if !a.available(key.family, false) || load[a.Name] > fewest {
			continue
		}
		if load[a.Name] < fewest {
			candidates.Accounts = nil
			fewest = load[a.Name]
		}
		candidates.Accounts = append(candidates.Accounts, a)
	}
	name := candidates.Choose(key.family, v.Routes[key.family], "")
	if name != "" {
		if len(b.pins) >= 512 {
			delete(b.pins, oldest)
		}
		b.pins[key] = assignment{name, now}
	}
	return name
}

func (b *branches) release(key branch, reservation assignment) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.pins[key] == reservation {
		delete(b.pins, key)
	}
}

func (v View) pin(g grant, agent string) (string, bool) {
	if agent != "" {
		for _, a := range v.Accounts {
			if a.Subagents && a.Enabled {
				return a.Name, true
			}
		}
	}
	if g.Profile != "" {
		for _, a := range v.Accounts {
			if a.source == digest(g.Profile) {
				return a.Name, true
			}
		}
		return "", true
	}
	return "", false
}

func (v View) retryAt(family, pin string) time.Time {
	var soon time.Time
	for _, a := range v.Accounts {
		if !a.Enabled || a.SignIn != "signed_in" || pin != "" && a.Name != pin || pin == "" && !a.Automatic {
			continue
		}
		t := a.blockedUntil(family, pin != "")
		if !t.IsZero() && (soon.IsZero() || t.Before(soon)) {
			soon = t
		}
	}
	return soon
}
