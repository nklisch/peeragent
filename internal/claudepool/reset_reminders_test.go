package claudepool

import (
	"strings"
	"testing"
	"time"

	"github.com/nklisch/peeragent/internal/accountpool"
)

func TestSavedResetRemindersComeOnceFromTheNotes(t *testing.T) {
	start := time.Now().UTC().Truncate(time.Second)
	s := notedPool(t, start)
	week := start.Add(60 * time.Hour)
	for _, name := range []string{"blue", "gray"} {
		must(t, s.NoteReset(name, "weekly", start.Add(30*time.Hour), start))
	}
	var said []string
	real := accountpool.Notifier
	accountpool.Notifier = func(title, body string) { said = append(said, title+": "+body) }
	defer func() { accountpool.Notifier = real }()
	step := func(at time.Time, want ...string) {
		t.Helper()
		said = nil
		must(t, s.RemindResets(at))
		if len(said) != len(want) {
			t.Fatalf("%q", said)
		}
		for i := range want {
			if !strings.HasPrefix(said[i], want[i]) {
				t.Fatalf("%q, want %q", said[i], want[i])
			}
		}
	}
	readWeek(t, s, "blue", 60, week, start)
	step(start)
	// One subscription in two rows is one reminder.
	readWeek(t, s, "blue", 100, week, start.Add(time.Minute))
	step(start.Add(time.Minute), "Claude account at its weekly limit: blue has a saved reset")
	step(start.Add(2 * time.Minute))
	day := start.Add(7 * time.Hour)
	step(day, "2 saved Claude resets expire")
	step(day.Add(time.Minute))

	// A reset marked used stays quiet. One refilled early is asked about.
	v := s.noted(t, day)
	must(t, s.MarkResetUsed("gray", v.Accounts[2].SavedResets.Resets[0].ID, true, day))
	readWeek(t, s, "blue", 0, week, day.Add(2*time.Minute))
	step(day.Add(2*time.Minute), "Did you use a saved Claude reset?: blue refilled early")
	step(day.Add(3 * time.Minute))
	step(start.Add(28*time.Hour), "Did you use a saved Claude reset?: blue")
	must(t, s.KeepReset("blue", start.Add(28*time.Hour)))
	step(start.Add(28*time.Hour+time.Minute), "A saved Claude reset expires")
	step(start.Add(29 * time.Hour))
	step(start.Add(31 * time.Hour))

	must(t, s.NoteReset("blue", "weekly", start.Add(100*time.Hour), start.Add(31*time.Hour)))
	must(t, s.Update(start, func(cfg *accountpool.Config, _ *accountpool.State) ([]accountpool.Event, error) {
		cfg.NotificationsOff = true
		return nil, nil
	}))
	step(start.Add(90 * time.Hour))
}
