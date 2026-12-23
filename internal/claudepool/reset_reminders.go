package claudepool

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/nklisch/peeragent/internal/accountpool"
	"github.com/nklisch/peeragent/internal/jobs"
)

const (
	remindersFile = "reset-reminders.json"
	remindersLock = "reset-reminders.lock"

	remindDay   = "day"
	remindHours = "hours"
	remindLimit = "limit"
	remindAsk   = "ask"

	// Marks outlive any window they speak of.
	reminderKept = 120 * 24 * time.Hour
)

// reminder is one thing to say about one saved reset, once.
type reminder struct {
	key, stage, name string
	expires          time.Time
}

// remindersDue lists what is worth saying at now: a reset expiring within a
// day, again within three hours, and a reset on an account at its weekly
// limit. A late start says only the most urgent. An account refilled early is
// asked about instead: its reset may already be used.
func (v View) remindersDue(now time.Time) []reminder {
	var due []reminder
	if v.Saved == nil {
		return nil
	}
	for _, c := range v.Saved.Order {
		i := slices.IndexFunc(v.Accounts, func(a Account) bool { return a.Name == c.Name })
		a := v.Accounts[i]
		r := a.SavedResets.Resets[c.Reset]
		// Any row of a subscription can speak for it. Keep one key for all.
		who := slices.Min(append([]string{a.Name}, a.SameAs...))
		add := func(stage string, parts ...string) {
			due = append(due, reminder{strings.Join(append([]string{stage, who}, parts...), "|"), stage, c.Name, c.ExpiresAt})
		}
		if at := a.SavedResets.RefilledAt; !at.IsZero() {
			add(remindAsk, at.UTC().Format(time.RFC3339))
			if left := c.ExpiresAt.Sub(now); !c.ExpiresAt.IsZero() && left > 0 && left <= 3*time.Hour {
				add(remindAsk, "last", c.ExpiresAt.UTC().Format(time.RFC3339))
			}
			continue
		}
		if left := c.ExpiresAt.Sub(now); !c.ExpiresAt.IsZero() && left > 0 && left <= 24*time.Hour {
			stage := remindDay
			if left <= 3*time.Hour {
				stage = remindHours
			}
			add(stage, r.Kind, r.Label, c.ExpiresAt.UTC().Format(time.RFC3339))
		}
		if c.Window == "weekly" && c.Used >= 100 && !r.Paused {
			// Reset times wander by a moment between replies.
			add(remindLimit, c.RefillsAt.UTC().Round(time.Hour).Format(time.RFC3339))
		}
	}
	return due
}

// RemindResets sends the desktop reminders that are due, each once. It works
// from the notes and the usage the pool already stored, and asks no one.
func (s Store) RemindResets(now time.Time) error {
	if err := s.WatchSavedResets(now); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	err := jobs.TryWithFileLock(s.Path(remindersLock), func() error {
		sent := map[string]time.Time{}
		data, err := os.ReadFile(s.Path(remindersFile))
		if err == nil {
			_ = json.Unmarshal(data, &sent)
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		v, err := s.Snapshot(now)
		if err != nil {
			return err
		}
		if err := s.AddSavedResets(&v, now); err != nil {
			return err
		}
		seen := map[string]bool{}
		due := slices.DeleteFunc(v.remindersDue(now), func(r reminder) bool {
			repeated := seen[r.key] || !sent[r.key].IsZero()
			seen[r.key] = true
			return repeated
		})
		if len(due) == 0 {
			return nil
		}
		cfg, _, err := s.Load()
		if err != nil {
			return err
		}
		if !cfg.NotificationsOff && accountpool.Notifier != nil {
			for _, stage := range []string{remindHours, remindDay, remindLimit, remindAsk} {
				if title, body := reminderText(stage, due); title != "" {
					accountpool.Notifier(title, body)
				}
			}
		}
		for _, r := range due {
			sent[r.key] = now
		}
		for key, at := range sent {
			if now.Sub(at) > reminderKept {
				delete(sent, key)
			}
		}
		out, err := json.MarshalIndent(sent, "", "  ")
		if err != nil {
			return err
		}
		return jobs.AtomicWriteFile(s.Path(remindersFile), append(out, '\n'), 0o600)
	})
	if errors.Is(err, jobs.ErrLockBusy) || errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// reminderText puts every reset of a stage in one notification, in the
// order the page suggests using them.
func reminderText(stage string, due []reminder) (title, body string) {
	var names []string
	var first time.Time
	n := 0
	for _, r := range due {
		if r.stage != stage {
			continue
		}
		n++
		if !slices.Contains(names, r.name) {
			names = append(names, r.name)
		}
		if first.IsZero() || r.expires.Before(first) {
			first = r.expires
		}
	}
	if n == 0 {
		return "", ""
	}
	list := strings.Join(names, ", ")
	if stage == remindAsk {
		return "Did you use a saved Claude reset?", list + " refilled early. Mark the reset used, or keep it, on the accounts page."
	}
	if stage == remindLimit {
		if len(names) == 1 {
			return "Claude account at its weekly limit", list + " has a saved reset. Use it from the accounts page."
		}
		return fmt.Sprintf("%d Claude accounts at their weekly limit", len(names)), "Each has a saved reset: " + list + ". Use them from the accounts page."
	}
	title = "A saved Claude reset expires "
	if n > 1 {
		title = fmt.Sprintf("%d saved Claude resets expire ", n)
	}
	return title + first.Local().Format("Mon 15:04"), "Unused on " + list + ". Use them from the accounts page."
}
