package claudepool

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"time"

	"github.com/nklisch/peeragent/internal/accountpool"
	"github.com/nklisch/peeragent/internal/jobs"
)

// Claude can grant an account saved resets: each refills a spent limit early,
// once, until it expires. Claude names them only to its own apps, so they are
// kept here as notes the user writes from what claude.ai shows. Nothing in
// peeragent asks Claude for them or spends one.
const (
	savedResetsFile = "saved-resets.json"
	savedResetsLock = "saved-resets.lock"

	// refillDrop is how far a week's used percent falls, before its own
	// refill, for the page to ask whether a saved reset was used.
	refillDrop = 20
)

// SavedReset is one noted grant.
type SavedReset struct {
	ID    string `json:"id,omitempty"`
	Kind  string `json:"kind,omitempty"`
	Label string `json:"label,omitempty"`
	Left  int    `json:"left"`
	Total int    `json:"total,omitempty"`
	// Clears names the limits it refills, as Claude spells them.
	Clears    []string  `json:"clears,omitempty"`
	ExpiresAt time.Time `json:"expires_at,omitzero"`
	Paused    bool      `json:"paused,omitempty"`
	// Used counts those marked used, kept until expiry so a slip can be undone.
	Used    int       `json:"used,omitempty"`
	UsedAt  time.Time `json:"used_at,omitzero"`
	AddedAt time.Time `json:"added_at,omitzero"`
}

// SavedResets are one account's notes.
type SavedResets struct {
	Resets []SavedReset `json:"resets"`
	// ReadAt dates notes that came from Claude's own list, before they were
	// kept by hand. CheckedAt is the last change made by hand.
	ReadAt    time.Time `json:"read_at,omitzero"`
	CheckedAt time.Time `json:"checked_at,omitzero"`
	// WeekPeak is the most of the current week seen used, and WeekEnds that
	// week's own refill. RefilledAt is when it was found refilled early.
	WeekPeak   int       `json:"week_peak,omitempty"`
	WeekEnds   time.Time `json:"week_ends,omitzero"`
	RefilledAt time.Time `json:"refilled_at,omitzero"`
}

func (r SavedReset) id() string {
	if r.ID != "" {
		return r.ID
	}
	sum := sha256.Sum256(fmt.Appendf(nil, "%s|%s|%d", r.Kind, r.Label, r.ExpiresAt.Unix()))
	return fmt.Sprintf("%x", sum[:6])
}

func (r SavedResets) noted() bool { return !r.ReadAt.IsZero() || !r.CheckedAt.IsZero() }

func (r SavedResets) stamp() time.Time {
	if r.CheckedAt.After(r.ReadAt) {
		return r.CheckedAt
	}
	return r.ReadAt
}

func (r SavedResets) left() int {
	n := 0
	for _, reset := range r.Resets {
		n += reset.Left
	}
	return n
}

// live drops notes past their expiry, soonest expiry first.
func (r SavedResets) live(now time.Time) SavedResets {
	kept := []SavedReset{}
	for _, reset := range r.Resets {
		if reset.ExpiresAt.IsZero() || reset.ExpiresAt.After(now) {
			reset.ID = reset.id()
			kept = append(kept, reset)
		}
	}
	slices.SortStableFunc(kept, func(a, b SavedReset) int {
		if a.ExpiresAt.IsZero() != b.ExpiresAt.IsZero() {
			if a.ExpiresAt.IsZero() {
				return 1
			}
			return -1
		}
		return a.ExpiresAt.Compare(b.ExpiresAt)
	})
	r.Resets = kept
	if r.left() == 0 {
		r.RefilledAt = time.Time{}
	}
	return r
}

func (s Store) loadSavedResets() (map[string]SavedResets, error) {
	all := map[string]SavedResets{}
	data, err := os.ReadFile(s.Path(savedResetsFile))
	if errors.Is(err, fs.ErrNotExist) {
		return all, nil
	}
	if err != nil || json.Unmarshal(data, &all) != nil || all == nil {
		return nil, errors.New("saved-resets.json: could not read file")
	}
	return all, nil
}

// subscriptions groups names signed in to one Claude account, in order. The
// identity that joins them never leaves the store.
func subscriptions(names []string, identity func(string) string) [][]string {
	at := map[string]int{}
	var groups [][]string
	for _, name := range names {
		key := identity(name)
		if key == "" {
			key = "row " + name
		}
		i, ok := at[key]
		if !ok {
			i = len(groups)
			at[key] = i
			groups = append(groups, nil)
		}
		groups[i] = append(groups[i], name)
	}
	return groups
}

func (s Store) identityOf(name string) string { return identity(s.ManagedAccountDir(name)) }

// newest picks a group's latest notes: they speak for every row in it.
func newest(all map[string]SavedResets, group []string) (SavedResets, bool) {
	var best SavedResets
	found := false
	for _, name := range group {
		if r, ok := all[name]; ok && r.noted() && (!found || r.stamp().After(best.stamp())) {
			best, found = r, true
		}
	}
	return best, found
}

// AddSavedResets puts the notes on the view. They live in their own file so a
// gateway or job on an older build cannot drop them when it rewrites state.
func (s Store) AddSavedResets(v *View, now time.Time) error {
	all, err := s.loadSavedResets()
	var names []string
	for _, a := range v.Accounts {
		if !a.Canceled {
			names = append(names, a.Name)
		}
	}
	v.summarize(subscriptions(names, s.identityOf), all, now)
	return err
}

// editSavedResets changes the notes of name's subscription, stored once under
// name. An unreadable file is refused: these notes have no other copy.
func (s Store) editSavedResets(name string, now time.Time, edit func(*SavedResets) error) error {
	return jobs.WithFileLock(s.Path(savedResetsLock), func() error {
		all, err := s.loadSavedResets()
		if err != nil {
			return err
		}
		cfg, _, err := s.Load()
		if err != nil {
			return err
		}
		if !cfg.Has(name) {
			return errors.New("unknown Claude account")
		}
		var names []string
		for _, a := range cfg.Accounts {
			names = append(names, a.Name)
		}
		for _, group := range subscriptions(names, s.identityOf) {
			if !slices.Contains(group, name) {
				continue
			}
			r, _ := newest(all, group)
			r = r.live(now)
			if err := edit(&r); err != nil {
				return err
			}
			for _, row := range group {
				delete(all, row)
			}
			all[name] = r
		}
		data, err := json.MarshalIndent(all, "", "  ")
		if err != nil {
			return err
		}
		return jobs.AtomicWriteFile(s.Path(savedResetsFile), append(data, '\n'), 0o600)
	})
}

// MarkResetUsed notes that the user spent one reset, or takes that back.
func (s Store) MarkResetUsed(name, id string, used bool, now time.Time) error {
	return s.editSavedResets(name, now, func(r *SavedResets) error {
		i := slices.IndexFunc(r.Resets, func(x SavedReset) bool { return x.ID == id })
		if i < 0 {
			return errors.New("that saved reset is no longer noted")
		}
		x := &r.Resets[i]
		switch {
		case used && x.Left > 0:
			x.Left, x.Used, x.UsedAt = x.Left-1, x.Used+1, now
		case !used && x.Used > 0:
			x.Left, x.Used = x.Left+1, x.Used-1
			if x.Used == 0 {
				x.UsedAt = time.Time{}
			}
		default:
			return errors.New("nothing to change on that saved reset")
		}
		r.CheckedAt = now
		// Either way the question is answered. Watch the week afresh.
		r.RefilledAt, r.WeekPeak, r.WeekEnds = time.Time{}, 0, time.Time{}
		return nil
	})
}

// NoteReset adds one reset the user saw on claude.ai.
func (s Store) NoteReset(name, refills string, expires, now time.Time) error {
	x := SavedReset{Kind: refills, Left: 1, Total: 1, ExpiresAt: expires.UTC(), AddedAt: now}
	switch refills {
	case "weekly":
		x.Label, x.Clears = "Full weekly reset", []string{"seven_day", "seven_day_overage_included"}
	case "fable":
		x.Label, x.Clears = "Fable reset", []string{"seven_day_overage_included"}
	case "session":
		x.Label, x.Clears = "Five-hour reset", []string{"five_hour"}
	default:
		return errors.New("choose what the reset refills")
	}
	if !expires.After(now) || expires.After(now.AddDate(2, 0, 0)) {
		return errors.New("choose a future expiry")
	}
	return s.editSavedResets(name, now, func(r *SavedResets) error {
		x.ID = fmt.Sprintf("hand-%x", now.UnixNano())
		r.Resets = append(r.Resets, x)
		r.CheckedAt = now
		return nil
	})
}

// NoteNoResets records that claude.ai shows none, or that an early refill was
// not a saved reset being used.
func (s Store) NoteNoResets(name string, now time.Time) error {
	return s.editSavedResets(name, now, func(r *SavedResets) error {
		if r.left() > 0 {
			return errors.New("mark its noted resets used instead")
		}
		r.CheckedAt = now
		return nil
	})
}

// KeepReset answers that an early refill was not a saved reset being used.
func (s Store) KeepReset(name string, now time.Time) error {
	return s.editSavedResets(name, now, func(r *SavedResets) error {
		r.RefilledAt, r.WeekPeak, r.WeekEnds = time.Time{}, 0, time.Time{}
		return nil
	})
}

// watchWeek follows the ordinary weekly reading of an account with notes. A
// week emptied before its own refill raises a question, never a decision.
func (r *SavedResets) watchWeek(q *accountpool.QuotaView, now time.Time) bool {
	if q == nil || q.Stale || r.left() == 0 {
		return false
	}
	i := slices.IndexFunc(q.Windows, func(w accountpool.Window) bool { return w.Window == "weekly" })
	if i < 0 || q.Windows[i].ResetAt.IsZero() {
		return false
	}
	used, ends := usedPercent(q.Windows[i]), q.Windows[i].ResetAt
	switch {
	case ends.Sub(r.WeekEnds).Abs() > time.Hour: // another week
		r.WeekPeak, r.WeekEnds = used, ends
	case used > r.WeekPeak:
		r.WeekPeak = used
	case r.WeekPeak-used >= refillDrop && r.RefilledAt.IsZero():
		// The reading may only now show a reset already marked used.
		if slices.ContainsFunc(r.Resets, func(x SavedReset) bool { return now.Sub(x.UsedAt) < time.Hour }) {
			r.WeekPeak = used
		} else {
			r.RefilledAt = now
		}
	default:
		return false
	}
	return true
}

// WatchSavedResets keeps each noted account's week and asks about early
// refills. It reads only what the pool already stored.
func (s Store) WatchSavedResets(now time.Time) error {
	v, err := s.Snapshot(now)
	if err != nil {
		return err
	}
	if err := s.AddSavedResets(&v, now); err != nil {
		return err
	}
	done := map[string]bool{}
	for _, a := range v.Accounts {
		if a.SavedResets == nil || done[a.Name] {
			continue
		}
		for _, name := range a.SameAs {
			done[name] = true
		}
		r := *a.SavedResets
		if !r.watchWeek(a.Groups[0].Quota, now) {
			continue
		}
		if err := s.editSavedResets(a.Name, now, func(r *SavedResets) error {
			r.watchWeek(a.Groups[0].Quota, now)
			return nil
		}); err != nil {
			return err
		}
	}
	return nil
}
