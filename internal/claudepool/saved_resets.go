package claudepool

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/nklisch/peeragent/internal/accountpool"
	"github.com/nklisch/peeragent/internal/jobs"
	"github.com/nklisch/peeragent/internal/version"
)

// Claude can grant an account saved resets: each refills a spent limit
// early, once, until it expires. Claude Code's get_usage reply leaves them
// out (its cedar_ember field is always null), as does its printed /usage, so
// they are read from the same usage report with the grants asked for. The
// pool only shows them. It keeps no grant ID and never claims one.
const (
	savedResetsFile = "saved-resets.json"
	savedResetsLock = "saved-resets.lock"

	// Grants change rarely, and the report shares its rate limit with usage.
	savedResetsEvery = 30 * time.Minute
	savedResetsRetry = 5 * time.Minute

	// Claude lists grants only for a client it knows and answers any other
	// with ineligible_reason "surface". If that answer appears for every
	// account, compare this with the client string of a current Claude Code.
	savedResetsAgent = "claude-cli/2.1.355 (external, cli) peeragent/" + version.Version
)

// Seam for tests.
var savedResetsURL = "https://api.anthropic.com/api/oauth/usage?cedar_ember=1&skip_spend=1"

var savedResetsClient = &http.Client{
	Timeout:       25 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

var errSavedResets = errors.New("Claude did not report saved resets")

// SavedReset is one grant with resets left.
type SavedReset struct {
	Kind  string `json:"kind,omitempty"`
	Label string `json:"label,omitempty"`
	Left  int    `json:"left"`
	Total int    `json:"total,omitempty"`
	// Clears names the limits it refills, as the provider spells them.
	Clears    []string  `json:"clears,omitempty"`
	ExpiresAt time.Time `json:"expires_at,omitzero"`
	Paused    bool      `json:"paused,omitempty"`
}

// SavedResets is the last answer for one account. A zero ReadAt means none
// has been read yet; a failed read keeps the answer before it.
type SavedResets struct {
	Resets []SavedReset `json:"resets"`
	ReadAt time.Time    `json:"read_at,omitzero"`
	Failed bool         `json:"failed,omitempty"`
	NextAt time.Time    `json:"next_at,omitzero"`
}

func (r SavedResets) live(now time.Time) SavedResets {
	kept := []SavedReset{}
	for _, reset := range r.Resets {
		if reset.ExpiresAt.IsZero() || reset.ExpiresAt.After(now) {
			kept = append(kept, reset)
		}
	}
	r.Resets = kept
	return r
}

// parseSavedResets reads the grants with resets left, soonest expiry first.
// ok is false when the report does not say, which is not the same as none.
func parseSavedResets(raw []byte) (resets []SavedReset, ok bool) {
	var report map[string]json.RawMessage
	if json.Unmarshal(raw, &report) != nil {
		return nil, false
	}
	block, ok := report["cedar_ember"]
	if !ok {
		return nil, false
	}
	var offer *struct {
		Eligible *bool  `json:"eligible"`
		Reason   string `json:"ineligible_reason"`
		Grants   []struct {
			Label  string   `json:"label"`
			Kind   string   `json:"type"`
			Left   int      `json:"resets_left"`
			Total  int      `json:"resets_total"`
			Clears []string `json:"clears"`
			Ends   string   `json:"ends_at"`
			Paused bool     `json:"paused"`
		} `json:"grants"`
	}
	if json.Unmarshal(block, &offer) != nil {
		return nil, false
	}
	if offer != nil && offer.Reason == "surface" {
		return nil, false
	}
	resets = []SavedReset{}
	if offer == nil || offer.Eligible != nil && !*offer.Eligible {
		return resets, true
	}
	for _, g := range offer.Grants {
		if g.Left > 0 {
			resets = append(resets, SavedReset{Kind: strings.TrimSpace(g.Kind), Label: strings.TrimSpace(g.Label), Left: g.Left, Total: g.Total,
				Clears: g.Clears, ExpiresAt: resetAt(g.Ends), Paused: g.Paused})
		}
	}
	slices.SortStableFunc(resets, func(a, b SavedReset) int {
		if a.ExpiresAt.IsZero() != b.ExpiresAt.IsZero() {
			if a.ExpiresAt.IsZero() {
				return 1
			}
			return -1
		}
		return a.ExpiresAt.Compare(b.ExpiresAt)
	})
	return resets, true
}

// askSavedResets sends one GET with the account's own access token. Its
// errors carry nothing from the reply.
func askSavedResets(ctx context.Context, access string) (resets []SavedReset, status int, wait time.Duration, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, savedResetsURL, nil)
	if err != nil {
		return nil, 0, 0, errSavedResets
	}
	req.Header.Set("Authorization", "Bearer "+access)
	req.Header.Set("Anthropic-Beta", "oauth-2025-04-20")
	req.Header.Set("Anthropic-Version", "2023-06-01")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", savedResetsAgent)
	resp, err := savedResetsClient.Do(req)
	if err != nil {
		return nil, 0, 0, errSavedResets
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, resp.StatusCode, retryAfter(resp.Header.Get("Retry-After"), time.Now()), errSavedResets
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, resp.StatusCode, 0, errSavedResets
	}
	resets, ok := parseSavedResets(raw)
	if !ok {
		return nil, resp.StatusCode, 0, errSavedResets
	}
	return resets, resp.StatusCode, 0, nil
}

// LoadSavedResets returns the last answers by account label.
func (s Store) LoadSavedResets() (map[string]SavedResets, error) {
	all := map[string]SavedResets{}
	data, err := os.ReadFile(s.Path(savedResetsFile))
	if errors.Is(err, fs.ErrNotExist) {
		return all, nil
	}
	if err != nil || json.Unmarshal(data, &all) != nil || all == nil {
		return map[string]SavedResets{}, errors.New("saved-resets.json: could not read file")
	}
	return all, nil
}

// AddSavedResets puts each account's last answer on the view. They live in
// their own file so a gateway or job on an older build cannot drop them when
// it rewrites the pool's state.
func (s Store) AddSavedResets(v *View, now time.Time) {
	all, _ := s.LoadSavedResets()
	for i := range v.Accounts {
		if r, ok := all[v.Accounts[i].Name]; ok {
			r = r.live(now)
			v.Accounts[i].SavedResets = &r
		}
	}
	v.summarize(func(name string) string { return identity(s.ManagedAccountDir(name)) }, now)
}

// SavedResetsDue says an account's saved resets are worth asking for again.
func (a Account) SavedResetsDue(now time.Time) bool {
	return a.Enabled && a.SignIn == "signed_in" && (a.SavedResets == nil || !now.Before(a.SavedResets.NextAt))
}

// markSignedOut records a login Claude Code has already given up on. A gateway
// on an older build can win every usage read without noticing it.
func (s Store) markSignedOut(name string, now time.Time) error {
	return s.Update(now, func(cfg *accountpool.Config, st *accountpool.State) ([]accountpool.Event, error) {
		// Look again under the lock: a sign-in may just have finished.
		a := st.Account(name)
		if !cfg.Has(name) || a.SignInBlocked() || !a.Probing(now).IsZero() || !missingLogin(s.ManagedAccountDir(name)) {
			return nil, nil
		}
		*st = st.Clone()
		a = st.Account(name)
		a.NeedsSignIn = now
		st.Accounts[name] = a
		return nil, nil
	})
}

// ReadSavedResets asks Claude which saved resets the account has and keeps
// the answer. It spends no quota and claims nothing. A failure never touches
// the account's usage or holds. A login found signed out is marked so.
func (s Store) ReadSavedResets(ctx context.Context, name string) (bool, error) {
	if !valid(name) {
		return false, errors.New("invalid label")
	}
	if s.moving() {
		return false, interrupted
	}
	access, err := s.access(ctx, name, "")
	var resets []SavedReset
	var wait time.Duration
	if err == nil {
		var status int
		resets, status, wait, err = askSavedResets(ctx, access)
		if status == http.StatusUnauthorized {
			if access, err = s.access(ctx, name, access); err == nil {
				resets, _, wait, err = askSavedResets(ctx, access)
			}
		}
	}
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	now := time.Now().UTC()
	if errors.Is(err, signIn) {
		if markErr := s.markSignedOut(name, now); markErr != nil {
			return false, errors.Join(err, markErr)
		}
	}
	saveErr := jobs.WithFileLock(s.Path(savedResetsLock), func() error {
		// An unreadable file holds only a cache: start it again.
		all, _ := s.LoadSavedResets()
		cfg, _, loadErr := s.Load()
		if loadErr != nil {
			return loadErr
		}
		for label := range all {
			if !cfg.Has(label) {
				delete(all, label)
			}
		}
		if !cfg.Has(name) {
			return nil
		}
		r := all[name]
		if err != nil {
			r.Failed, r.NextAt = true, now.Add(max(wait, savedResetsRetry))
		} else {
			r = SavedResets{Resets: resets, ReadAt: now, NextAt: now.Add(savedResetsEvery)}
		}
		all[name] = r
		data, encodeErr := json.MarshalIndent(all, "", "  ")
		if encodeErr != nil {
			return encodeErr
		}
		return jobs.AtomicWriteFile(s.Path(savedResetsFile), append(data, '\n'), 0o600)
	})
	return err == nil, errors.Join(err, saveErr)
}
