package claudepool

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/nklisch/peeragent/internal/accountpool"
)

// notedPool has blue and blue-again on one subscription, and gray.
func notedPool(t *testing.T, now time.Time) Store {
	t.Helper()
	s := Store{accountpool.Store{Root: filepath.Join(t.TempDir(), "pool"), Spec: spec}}
	must(t, s.Update(now, func(cfg *accountpool.Config, _ *accountpool.State) ([]accountpool.Event, error) {
		for _, name := range []string{"blue", "blue-again", "gray"} {
			cfg.Accounts = append(cfg.Accounts, accountpool.Account{Name: name, Enabled: true, Automatic: true})
		}
		return nil, nil
	}))
	for name, id := range map[string]string{"blue": "one", "blue-again": "one", "gray": "two"} {
		must(t, os.MkdirAll(s.ManagedAccountDir(name), 0700))
		must(t, os.WriteFile(filepath.Join(s.ManagedAccountDir(name), ".claude.json"), []byte(`{"oauthAccount":{"accountUuid":"`+id+`"}}`), 0600))
	}
	return s
}

func (s Store) noted(t *testing.T, now time.Time) View {
	t.Helper()
	v, err := s.Snapshot(now)
	must(t, err)
	must(t, s.AddSavedResets(&v, now))
	return v
}

func readWeek(t *testing.T, s Store, name string, used float64, ends, at time.Time) {
	t.Helper()
	must(t, s.KeepReadings(name, accountpool.Readings{Groups: map[string]accountpool.GroupQuota{general: {Windows: []accountpool.Window{
		{ID: "weekly", Window: "weekly", Fraction: 1 - used/100, ResetAt: ends}}}}}, "probe", at))
}

func TestSavedResetNotesAreKeptByHandForTheWholeSubscription(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	s := notedPool(t, now)
	expires := now.Add(50 * time.Hour)
	stamp := func(at time.Time) string { return at.Format(time.RFC3339) }
	// The list earlier releases read, one answer per row and one never read.
	must(t, os.WriteFile(s.Path(savedResetsFile), []byte(`{
		"blue":{"resets":[{"kind":"weekly","label":"Full","left":1,"total":1,"clears":["seven_day"],"expires_at":"`+stamp(expires)+`"}],"read_at":"`+stamp(now.Add(-time.Hour))+`","next_at":"`+stamp(now)+`"},
		"blue-again":{"resets":[{"kind":"weekly","label":"Full","left":1,"total":1,"clears":["seven_day"],"expires_at":"`+stamp(expires)+`"}],"read_at":"`+stamp(now.Add(-2*time.Hour))+`"},
		"gray":{"resets":null,"failed":true}}`), 0600))
	v := s.noted(t, now)
	if v.Saved.Total != 1 || v.Saved.Accounts != 1 || len(v.Saved.Unchecked) != 1 || v.Saved.Unchecked[0] != "gray" || !v.Saved.ReadAt.Equal(now.Add(-time.Hour)) || v.Accounts[2].SavedResets != nil {
		t.Fatalf("%+v", v.Saved)
	}

	// Marked used on one row, it is used on both, and can be taken back.
	id := v.Accounts[1].SavedResets.Resets[0].ID
	must(t, s.MarkResetUsed("blue-again", id, true, now))
	v = s.noted(t, now)
	if v.Saved.Total != 0 || len(v.Saved.Order) != 0 || v.Accounts[0].SavedResets.Resets[0].Used != 1 {
		t.Fatalf("%+v %+v", v.Saved, v.Accounts[0].SavedResets)
	}
	if s.MarkResetUsed("blue", id, true, now) == nil {
		t.Fatal("one reset was used twice")
	}
	must(t, s.MarkResetUsed("blue", id, false, now))
	if v = s.noted(t, now); v.Saved.Total != 1 {
		t.Fatalf("%+v", v.Saved)
	}

	// Added by hand, and gone by itself at its expiry.
	for _, bad := range []struct {
		refills string
		at      time.Time
	}{{"weekly", now}, {"everything", expires}} {
		if s.NoteReset("gray", bad.refills, bad.at, now) == nil {
			t.Fatal("accepted", bad)
		}
	}
	must(t, s.NoteReset("gray", "fable", expires.Add(time.Hour), now))
	if v = s.noted(t, now); v.Saved.Total != 2 || len(v.Saved.Unchecked) != 0 {
		t.Fatalf("%+v", v.Saved)
	}
	if s.NoteNoResets("gray", now) == nil {
		t.Fatal("a noted reset vanished without being marked used")
	}
	if v = s.noted(t, expires.Add(time.Minute)); v.Saved.Total != 1 || v.Saved.Order[0].Name != "gray" {
		t.Fatalf("%+v", v.Saved)
	}

	// Notes have no other copy: a damaged file is never overwritten.
	must(t, os.WriteFile(s.Path(savedResetsFile), []byte("{"), 0600))
	if s.NoteReset("gray", "weekly", expires, now) == nil {
		t.Fatal("overwrote unreadable notes")
	}
}

func TestEarlyRefillAsksWhetherTheResetWasUsed(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	s := notedPool(t, now)
	week := now.Add(60 * time.Hour)
	for _, name := range []string{"blue", "gray"} {
		must(t, s.NoteReset(name, "weekly", now.Add(50*time.Hour), now))
	}
	asked := func(at time.Time) (blue, gray bool) {
		t.Helper()
		must(t, s.WatchSavedResets(at))
		v := s.noted(t, at)
		return !v.Accounts[0].SavedResets.RefilledAt.IsZero(), !v.Accounts[2].SavedResets.RefilledAt.IsZero()
	}
	readWeek(t, s, "blue", 100, week, now)
	readWeek(t, s, "gray", 100, now.Add(time.Minute), now)
	if b, g := asked(now); b || g {
		t.Fatal("asked with nothing refilled")
	}
	// Blue empties early. Gray's week simply ended.
	later := now.Add(2 * time.Minute)
	readWeek(t, s, "blue", 1, week, later)
	readWeek(t, s, "gray", 0, later.Add(7*24*time.Hour), later)
	if b, g := asked(later); !b || g {
		t.Fatal(b, g)
	}
	if v := s.noted(t, later); v.Saved.Total != 2 {
		t.Fatal("a refill decided for the user")
	}
	must(t, s.KeepReset("blue", later))
	if b, _ := asked(later.Add(time.Minute)); b {
		t.Fatal("asked again after the answer")
	}
}

func TestLoginClearedByClaudeCodeNeedsSignIn(t *testing.T) {
	now := time.Now().UTC()
	s := notedPool(t, now)
	for name, login := range map[string]savedLogin{"blue": {}, "gray": {Access: "gray-access"}} {
		must(t, writeRecord(filepath.Join(s.ManagedAccountDir(name), credentials), login.native("max")))
	}
	v, err := s.Snapshot(now)
	must(t, err)
	must(t, s.MarkCleared(v, now))
	v, err = s.Snapshot(now)
	must(t, err)
	if v.Accounts[0].SignIn != "needs_sign_in" || v.Accounts[0].Groups[0].State != "needs_sign_in" {
		t.Fatalf("%+v", v.Accounts[0].AccountStatus)
	}
	if v.Accounts[2].SignIn != "signed_in" || missingLogin(s.ManagedAccountDir("gray")) {
		t.Fatal("a login with an access token and no expiry is not signed out")
	}
}
