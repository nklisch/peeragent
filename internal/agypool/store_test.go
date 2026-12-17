package agypool

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/nklisch/peeragent/internal/gemini"
)

func TestStoreUpdatesUnderTheLockLoseNothing(t *testing.T) {
	store := Store{Root: t.TempDir()}
	const n = 12
	names := make([]string, n)
	if err := store.Update(t0, func(cfg *Config, _ *State) ([]Event, error) {
		for i := range names {
			names[i] = fmt.Sprintf("acct%d", i)
			cfg.Accounts = append(cfg.Accounts, Account{Name: names[i], Enabled: true, Automatic: true})
		}
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for _, name := range names {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- store.Update(t0, func(_ *Config, st *State) ([]Event, error) {
				var events []Event
				*st, events = Observe(*st, name, "gemini-4-neon", quota("gemini-4-neon", t0.Add(time.Hour)), "job", t0)
				return events, nil
			})
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	_, st, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range names {
		if !st.Accounts[name].Held(Spec, gemini.QuotaGroupGemini, t0) {
			t.Fatalf("%s lost its hold: %+v", name, st.Accounts[name])
		}
	}
	events, err := store.Events()
	if err != nil || len(events) != n {
		t.Fatalf("events %d %v", len(events), err)
	}
	if runtime.GOOS != "windows" {
		for _, file := range []string{"pool.json", "state.json", "pool.sqlite"} {
			info, err := os.Stat(filepath.Join(store.Root, file))
			if err != nil || info.Mode().Perm() != 0o600 {
				t.Fatalf("%s: %v %v", file, info.Mode(), err)
			}
		}
	}
}

func TestEventsKeepTheLastFiveHundred(t *testing.T) {
	store := Store{Root: t.TempDir()}
	for i := range 3 {
		if err := store.Update(t0, func(*Config, *State) ([]Event, error) {
			var events []Event
			for j := range 200 {
				events = append(events, Event{At: t0, Kind: EventTested, Text: fmt.Sprint(i*200 + j)})
			}
			return events, nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	events, err := store.Events()
	if err != nil || len(events) != 500 || events[0].Text != "100" || events[len(events)-1].Text != "599" {
		t.Fatalf("%d events from %q: %v", len(events), events[0].Text, err)
	}
}

func TestPrepareMakesThePrivateFolderAndLinksTheUserConfig(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	userConfig := filepath.Join(home, ".gemini", "config")
	if err := os.MkdirAll(userConfig, 0o755); err != nil {
		t.Fatal(err)
	}
	store := Store{Root: filepath.Join(t.TempDir(), "pool")}
	for range 2 {
		if err := store.Prepare("main"); err != nil {
			t.Fatal(err)
		}
	}
	dir := store.AccountDir("main")
	settings, err := os.ReadFile(filepath.Join(dir, gemini.AppDataDir, "settings.json"))
	if err != nil || string(settings) != `{"auth":{"type":"oauth-personal"}}`+"\n" {
		t.Fatalf("settings %q %v", settings, err)
	}
	if target, err := os.Readlink(filepath.Join(dir, "config")); err != nil || filepath.Clean(target) != userConfig {
		t.Fatalf("config link %q %v", target, err)
	}
	if runtime.GOOS != "windows" {
		for _, folder := range []string{store.Root, dir, filepath.Join(dir, gemini.AppDataDir)} {
			if info, err := os.Stat(folder); err != nil || info.Mode().Perm() != 0o700 {
				t.Fatalf("%s: %v %v", folder, info.Mode(), err)
			}
		}
	}
	// Removing the account deletes its folder and never what config links to.
	if err := os.WriteFile(filepath.Join(userConfig, "keep"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := store.RemoveFolder("main"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("folder still there: %v", err)
	}
	if _, err := os.Stat(filepath.Join(userConfig, "keep")); err != nil {
		t.Fatalf("the user's config was touched: %v", err)
	}
	if err := store.Prepare("../escape"); err == nil {
		t.Fatal("an account name left the pool")
	}
}

// pool.json is the commit point: an account it names has its state already,
// and an update that fails leaves no half-added account to run on.
func TestAnAccountIsCommittedWithItsState(t *testing.T) {
	signedOut := gemini.Outcome{Kind: gemini.KindSignIn, Message: "Authentication required"}
	add := func(store Store, blocker string) error {
		return store.Update(t0, func(cfg *Config, st *State) ([]Event, error) {
			// Block the destination after the read, whatever temporary file the writer uses.
			if blocker != "" {
				if err := os.Mkdir(blocker, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			cfg.Accounts = append(cfg.Accounts, Account{Name: "x", Enabled: true, Automatic: true})
			*st, _ = Observe(*st, "x", "", signedOut, "", t0)
			return nil, nil
		})
	}
	for _, failing := range []string{"pool.json", "state.json"} {
		store := Store{Root: t.TempDir()}
		blocker := filepath.Join(store.Root, failing)
		if err := add(store, blocker); err == nil {
			t.Fatalf("%s: the update succeeded", failing)
		}
		if err := os.Remove(blocker); err != nil {
			t.Fatal(err)
		}
		if cfg, _, err := store.Load(); err != nil || cfg.Has("x") {
			t.Fatalf("%s: x was added without its state: %+v %v", failing, cfg, err)
		}
		// The next update drops state left for an account the pool lacks.
		if err := store.Update(t0, func(*Config, *State) ([]Event, error) { return nil, nil }); err != nil {
			t.Fatal(err)
		}
		if _, st, _ := store.Load(); len(st.Accounts) != 0 {
			t.Fatalf("%s: stray state %+v", failing, st.Accounts)
		}
	}
	store := Store{Root: t.TempDir()}
	if err := add(store, ""); err != nil {
		t.Fatal(err)
	}
	if cfg, st, _ := store.Load(); !cfg.Has("x") || st.Accounts["x"].NeedsSignIn.IsZero() {
		t.Fatalf("committed without its sign-in block: %+v %+v", cfg, st)
	}
}
