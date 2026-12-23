package claudepool

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nklisch/peeragent/internal/accountpool"
)

func TestSavedResetRemindersComeOnceAndNotForASpentReset(t *testing.T) {
	s := Store{accountpool.Store{Root: filepath.Join(t.TempDir(), "pool"), Spec: spec}}
	start := time.Now().UTC().Truncate(time.Second)
	expires := start.Add(30 * time.Hour)
	week := start.Add(60 * time.Hour)
	names := []string{"blue", "blue-again", "gray", "used-up"}
	must(t, s.Update(start, func(cfg *accountpool.Config, _ *accountpool.State) ([]accountpool.Event, error) {
		for _, name := range names {
			cfg.Accounts = append(cfg.Accounts, accountpool.Account{Name: name, Enabled: true, Automatic: true})
		}
		return nil, nil
	}))
	for i, name := range names {
		must(t, os.MkdirAll(s.ManagedAccountDir(name), 0700))
		id := []string{"one", "one", "two", "three"}[i]
		must(t, os.WriteFile(filepath.Join(s.ManagedAccountDir(name), ".claude.json"), []byte(`{"oauthAccount":{"accountUuid":"`+id+`"}}`), 0600))
	}
	held := map[string]int{"blue": 1, "blue-again": 1, "gray": 1, "used-up": 1}
	save := func() {
		all := map[string]SavedResets{}
		for name, n := range held {
			r := SavedResets{ReadAt: start, NextAt: start.Add(time.Hour), Resets: []SavedReset{}}
			if n > 0 {
				r.Resets = append(r.Resets, SavedReset{Label: "Full", Left: n, Clears: []string{"seven_day"}, ExpiresAt: expires})
			}
			all[name] = r
		}
		raw, _ := json.Marshal(all)
		must(t, os.WriteFile(s.Path(savedResetsFile), raw, 0600))
	}
	save()
	usage := func(name string, left float64, at time.Time) {
		must(t, s.KeepReadings(name, accountpool.Readings{Groups: map[string]accountpool.GroupQuota{general: {Windows: []accountpool.Window{
			{ID: "weekly", Window: "weekly", Fraction: left, ResetAt: week}}}}}, "probe", at))
	}
	var said, asked []string
	real := accountpool.Notifier
	accountpool.Notifier = func(title, body string) { said = append(said, title+": "+body) }
	defer func() { accountpool.Notifier = real }()
	read := func(_ context.Context, name string) (bool, error) {
		asked = append(asked, name)
		if name == "used-up" {
			held[name] = 0 // spent on claude.ai since the last answer
			save()
		}
		if name == "gray" {
			return false, errors.New("could not be read")
		}
		return true, nil
	}
	step := func(at time.Time, want ...string) {
		t.Helper()
		said, asked = nil, nil
		must(t, s.RemindResets(context.Background(), read, at))
		if len(said) != len(want) {
			t.Fatalf("%q", said)
		}
		for i := range want {
			if !strings.HasPrefix(said[i], want[i]) {
				t.Fatalf("%q, want %q", said[i], want[i])
			}
		}
	}

	usage("blue", .4, start)
	step(start)
	if len(asked) != 0 {
		t.Fatal("asked with nothing due", asked)
	}
	// One subscription in two rows is one reminder.
	usage("blue", 0, start.Add(time.Minute))
	step(start.Add(time.Minute), "Claude account at its weekly limit: blue has a saved reset")
	step(start.Add(2 * time.Minute))
	if len(asked) != 0 {
		t.Fatal("asked again after the reminder", asked)
	}
	day := start.Add(7 * time.Hour)
	step(day, "2 saved Claude resets expire")
	if !strings.Contains(said[0], "blue") || !strings.Contains(said[0], "gray") || strings.Contains(said[0], "used-up") || !slices.Contains(asked, "used-up") {
		t.Fatalf("%q asked %q", said, asked)
	}
	step(day.Add(time.Minute))
	step(start.Add(28*time.Hour), "2 saved Claude resets expire")
	step(start.Add(29 * time.Hour))
	step(start.Add(31 * time.Hour))

	// Turned off, a reminder passes in silence and does not queue up.
	expires = start.Add(100 * time.Hour)
	save()
	must(t, s.Update(start, func(cfg *accountpool.Config, _ *accountpool.State) ([]accountpool.Event, error) {
		cfg.NotificationsOff = true
		return nil, nil
	}))
	step(start.Add(90 * time.Hour))
}
