package agypool

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/nklisch/peeragent/internal/gemini"
)

// told collects the notifications this package's tests send.
var told []string

func TestMain(m *testing.M) {
	Notifier = func(title, body string) { told = append(told, title+": "+body) }
	os.Exit(m.Run())
}

func TestNotificationsAreToldOncePerEvent(t *testing.T) {
	store := Store{Root: t.TempDir()}
	record := func(events ...Event) {
		t.Helper()
		if err := store.Update(t0, func(cfg *Config, _ *State) ([]Event, error) {
			if !cfg.Has("a") {
				cfg.Accounts = append(cfg.Accounts, Account{Name: "a", Enabled: true, Automatic: true})
			}
			return events, nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	spent := Event{At: t0, Kind: EventPoolSpent, Group: gemini.QuotaGroupGemini, Until: t0.Add(time.Hour)}
	told = nil
	record(spent)
	record(spent, spent)
	if len(told) != 1 || !strings.Contains(told[0], "Every account is spent for Gemini models") {
		t.Fatalf("all spent twice: %q", told)
	}
	// Another group's spell is its own; a job finding an account ends one.
	record(Event{At: t0, Kind: EventPoolSpent, Group: gemini.QuotaGroupNonGoogle})
	record(Event{At: t0, Kind: EventActive, Account: "a", Group: gemini.QuotaGroupGemini})
	record(spent)
	if len(told) != 3 {
		t.Fatalf("after the spell ended: %q", told)
	}

	told = nil
	signIn := Event{At: t0, Kind: EventNeedsSignIn, Account: "a"}
	record(signIn)
	record(signIn)
	record(Event{At: t0, Kind: EventSignedIn, Account: "a"}, signIn)
	if len(told) != 2 || !strings.Contains(told[0], "a needs signing in") {
		t.Fatalf("needs sign-in: %q", told)
	}

	// Control: an event that tells nothing, and the off switch.
	told = nil
	record(Event{At: t0, Kind: EventHeld, Account: "a", Group: gemini.QuotaGroupGemini})
	if err := store.Update(t0, func(cfg *Config, _ *State) ([]Event, error) {
		cfg.NotificationsOff = true
		return []Event{{At: t0, Kind: EventNeedsVerify, Account: "a"}}, nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(told) != 0 {
		t.Fatalf("told %q", told)
	}
}
