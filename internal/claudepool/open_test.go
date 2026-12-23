package claudepool

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nklisch/peeragent/internal/accountpool"
	"github.com/nklisch/peeragent/internal/browserprofile"
)

func writeClaudeProfile(t *testing.T, s Store, name, uuid, email string) {
	t.Helper()
	dir := s.ManagedAccountDir(name)
	must(t, os.MkdirAll(dir, 0o700))
	payload := map[string]any{
		"oauthAccount": map[string]string{
			"accountUuid":  uuid,
			"emailAddress": email,
		},
	}
	raw, err := json.Marshal(payload)
	must(t, err)
	must(t, os.WriteFile(filepath.Join(dir, ".claude.json"), raw, 0o600))
}

func TestResolveOpenTargetSharesProfileAcrossDuplicateSubscriptions(t *testing.T) {
	t.Setenv("PEERAGENT_STATE_DIR", t.TempDir())
	s := Store{accountpool.Store{Root: filepath.Join(t.TempDir(), "pool"), Spec: spec}}
	now := time.Now().UTC()
	must(t, s.Update(now, func(cfg *accountpool.Config, _ *accountpool.State) ([]accountpool.Event, error) {
		cfg.Accounts = []accountpool.Account{
			{Name: "alpha", Enabled: true, Automatic: true},
			{Name: "alpha-copy-1", Enabled: true, Automatic: true},
			{Name: "alpha-copy-2", Enabled: true, Automatic: true},
			{Name: "beta", Enabled: true, Automatic: true},
		}
		return nil, nil
	}))
	writeClaudeProfile(t, s, "alpha", "sub-uuid-1", "alpha@example.test")
	writeClaudeProfile(t, s, "alpha-copy-1", "sub-uuid-1", "alpha@example.test")
	writeClaudeProfile(t, s, "alpha-copy-2", "sub-uuid-1", "alpha@example.test")
	writeClaudeProfile(t, s, "beta", "sub-uuid-2", "")

	t1, err := s.ResolveOpenTarget("alpha")
	must(t, err)
	t2, err := s.ResolveOpenTarget("alpha-copy-1")
	must(t, err)
	t3, err := s.ResolveOpenTarget("alpha-copy-2")
	must(t, err)
	tb, err := s.ResolveOpenTarget("beta")
	must(t, err)

	if t1.ProfileDir != t2.ProfileDir || t1.ProfileDir != t3.ProfileDir {
		t.Fatalf("duplicate rows must share one profile folder: %q, %q, %q", t1.ProfileDir, t2.ProfileDir, t3.ProfileDir)
	}
	if t1.ProfileDir == tb.ProfileDir {
		t.Fatalf("distinct subscriptions must keep separate profile folders: %q", t1.ProfileDir)
	}
	if t1.WindowName != "Claude — alpha@example.test (alpha)" {
		t.Fatalf("window name = %q", t1.WindowName)
	}
	if tb.WindowName != "Claude — beta" {
		t.Fatalf("window name without email = %q", tb.WindowName)
	}
	if !slices.Equal(t1.SameAs, []string{"alpha-copy-1", "alpha-copy-2"}) {
		t.Fatalf("SameAs = %q", t1.SameAs)
	}
	if _, err := s.ResolveOpenTarget("missing"); err == nil {
		t.Fatal("expected error for unknown account")
	}
}

func TestResetOpenPlanFollowsSuggestedOrderAndOpensTripleAccountOnce(t *testing.T) {
	t.Setenv("PEERAGENT_STATE_DIR", t.TempDir())
	s := Store{accountpool.Store{Root: filepath.Join(t.TempDir(), "pool"), Spec: spec}}
	now := time.Now().UTC().Truncate(time.Second)
	must(t, s.Update(now, func(cfg *accountpool.Config, _ *accountpool.State) ([]accountpool.Event, error) {
		cfg.Accounts = []accountpool.Account{
			{Name: "light", Enabled: true, Automatic: true},
			{Name: "triple-a", Enabled: true, Automatic: true},
			{Name: "triple-b", Enabled: true, Automatic: true},
			{Name: "triple-c", Enabled: true, Automatic: true},
			{Name: "urgent", Enabled: true, Automatic: true},
			{Name: "empty", Enabled: true, Automatic: true},
			{Name: "unread", Enabled: true, Automatic: true},
		}
		return nil, nil
	}))
	writeClaudeProfile(t, s, "light", "uuid-light", "light@example.test")
	writeClaudeProfile(t, s, "triple-a", "uuid-triple", "triple@example.test")
	writeClaudeProfile(t, s, "triple-b", "uuid-triple", "triple@example.test")
	writeClaudeProfile(t, s, "triple-c", "uuid-triple", "triple@example.test")
	writeClaudeProfile(t, s, "urgent", "uuid-urgent", "urgent@example.test")
	writeClaudeProfile(t, s, "empty", "uuid-empty", "empty@example.test")
	writeClaudeProfile(t, s, "unread", "uuid-unread", "unread@example.test")

	setQuota := func(name string, used float64, refill time.Duration) {
		must(t, s.KeepReadings(name, accountpool.Readings{
			Groups: map[string]accountpool.GroupQuota{
				general: {Windows: []accountpool.Window{
					{ID: "weekly", Window: "weekly", Fraction: 1 - used/100, ResetAt: now.Add(refill)},
					{ID: "fable", Window: "fable", Fraction: 0.7, ResetAt: now.Add(refill)},
				}},
			},
		}, "probe", now))
	}
	setQuota("light", 40, 100*time.Hour)
	setQuota("triple-a", 98, 60*time.Hour)
	setQuota("triple-b", 98, 60*time.Hour)
	setQuota("triple-c", 98, 60*time.Hour)
	setQuota("urgent", 100, 96*time.Hour)
	setQuota("empty", 100, 96*time.Hour)
	setQuota("unread", 100, 96*time.Hour)

	full := SavedReset{Label: "Full reset", Left: 1, Clears: []string{"seven_day", "seven_day_overage_included"}, ExpiresAt: now.Add(48 * time.Hour)}
	fable := SavedReset{Label: "Fable reset", Left: 1, Clears: []string{"seven_day_overage_included"}, ExpiresAt: now.Add(240 * time.Hour)}
	saved := map[string]SavedResets{
		"light":    {ReadAt: now, Resets: []SavedReset{full, fable}},
		"triple-a": {ReadAt: now.Add(-2 * time.Hour), Resets: []SavedReset{full}},
		"triple-b": {ReadAt: now, Resets: []SavedReset{full}},
		"triple-c": {ReadAt: now.Add(-time.Hour), Resets: []SavedReset{full}},
		"urgent":   {ReadAt: now, Resets: []SavedReset{full}},
		"empty":    {ReadAt: now, Resets: []SavedReset{}},
	}
	raw, err := json.Marshal(saved)
	must(t, err)
	must(t, os.WriteFile(s.Path(savedResetsFile), raw, 0o600))

	targets, unread, err := s.ResetOpenPlan(now)
	must(t, err)

	var names []string
	for _, target := range targets {
		names = append(names, target.Name)
	}
	// urgent (100% * 96h) > triple-a (98% * 60h, first fresh row of the triple) > light (wait, 2 resets deduplicated to 1 open).
	want := []string{"urgent", "triple-a", "light"}
	if !slices.Equal(names, want) {
		t.Fatalf("order = %q, want %q", names, want)
	}
	if !slices.Equal(targets[1].SameAs, []string{"triple-b", "triple-c"}) {
		t.Fatalf("triple SameAs = %q", targets[1].SameAs)
	}
	if len(targets[2].Resets) != 2 {
		t.Fatalf("light should group both resets into one open, got %d", len(targets[2].Resets))
	}
	if !slices.Equal(unread, []string{"unread"}) {
		t.Fatalf("unread = %q, want [unread]", unread)
	}
}

func TestOpenAccountReportsMissingBrowserAndLaunchesFakeBrowser(t *testing.T) {
	t.Setenv("PEERAGENT_STATE_DIR", t.TempDir())
	s := Store{accountpool.Store{Root: filepath.Join(t.TempDir(), "pool"), Spec: spec}}
	now := time.Now().UTC()
	must(t, s.Update(now, func(cfg *accountpool.Config, _ *accountpool.State) ([]accountpool.Event, error) {
		cfg.Accounts = []accountpool.Account{{Name: "alpha", Enabled: true, Automatic: true}}
		return nil, nil
	}))
	writeClaudeProfile(t, s, "alpha", "uuid-alpha", "alpha@example.test")

	// Missing browser via broken PEERAGENT_BROWSER override is reported clearly.
	t.Setenv(browserprofile.EnvBrowser, filepath.Join(t.TempDir(), "no-such-browser"))
	_, _, err := s.OpenAccount("alpha", OpenOptions{})
	if err == nil || !strings.Contains(err.Error(), browserprofile.EnvBrowser) {
		t.Fatalf("expected missing browser error, got %v", err)
	}

	// Fake browser launch creates the private profile folder and passes expected args.
	if runtime.GOOS == "windows" {
		return
	}
	dir := t.TempDir()
	outFile := filepath.Join(dir, "args.txt")
	fakeBin := filepath.Join(dir, "fake-browser")
	must(t, os.WriteFile(fakeBin, []byte("#!/bin/sh\nprintf '%s\\n' \"$@\" > "+outFile+"\n"), 0o755))

	target, proc, err := s.OpenAccount("alpha", OpenOptions{Browser: fakeBin})
	must(t, err)
	must(t, proc.Wait())
	if !target.ProfileCreated {
		t.Fatal("expected ProfileCreated=true on first open")
	}
	info, err := os.Stat(target.ProfileDir)
	must(t, err)
	if perm := info.Mode().Perm(); perm != 0o700 {
		t.Fatalf("profile dir mode = %04o, want 0700", perm)
	}
	raw, err := os.ReadFile(outFile)
	must(t, err)
	argsText := string(raw)
	for _, want := range []string{"--user-data-dir=" + target.ProfileDir, "--window-name=Claude — alpha@example.test (alpha)", UsagePageURL} {
		if !strings.Contains(argsText, want) {
			t.Fatalf("launched args missing %q:\n%s", want, argsText)
		}
	}

	// Second open reuses the existing profile folder.
	target2, proc2, err := s.OpenAccount("alpha", OpenOptions{Browser: fakeBin})
	must(t, err)
	must(t, proc2.Wait())
	if target2.ProfileCreated || target2.ProfileDir != target.ProfileDir {
		t.Fatalf("second open should reuse profile: %+v vs %+v", target2, target)
	}
	if errors.Is(err, browserprofile.ErrNoBrowser) {
		t.Fatal("unexpected ErrNoBrowser")
	}
}

func TestOpenAccountRealChromiumStandIn(t *testing.T) {
	if os.Getenv("CI") != "" {
		t.Skip("skip real browser stand-in test in CI container")
	}
	if _, err := browserprofile.FindBrowser(); err != nil {
		t.Skipf("no Chromium-family browser installed: %v", err)
	}
	t.Setenv("PEERAGENT_STATE_DIR", t.TempDir())
	s := Store{accountpool.Store{Root: filepath.Join(t.TempDir(), "pool"), Spec: spec}}
	now := time.Now().UTC().Truncate(time.Second)
	must(t, s.Update(now, func(cfg *accountpool.Config, _ *accountpool.State) ([]accountpool.Event, error) {
		cfg.Accounts = []accountpool.Account{
			{Name: "acct-one", Enabled: true, Automatic: true},
			{Name: "acct-one-b", Enabled: true, Automatic: true},
			{Name: "acct-one-c", Enabled: true, Automatic: true},
			{Name: "acct-two", Enabled: true, Automatic: true},
		}
		return nil, nil
	}))
	writeClaudeProfile(t, s, "acct-one", "standin-uuid-1", "one@example.test")
	writeClaudeProfile(t, s, "acct-one-b", "standin-uuid-1", "one@example.test")
	writeClaudeProfile(t, s, "acct-one-c", "standin-uuid-1", "one@example.test")
	writeClaudeProfile(t, s, "acct-two", "standin-uuid-2", "two@example.test")

	var mu sync.Mutex
	var usageCookies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/signin":
			who := r.URL.Query().Get("as")
			http.SetCookie(w, &http.Cookie{Name: "standin_user", Value: who, Path: "/", MaxAge: 86400})
			_, _ = w.Write([]byte("<html><body>signed in as " + who + "</body></html>"))
		case "/usage":
			val := ""
			if c, err := r.Cookie("standin_user"); err == nil {
				val = c.Value
			}
			mu.Lock()
			usageCookies = append(usageCookies, val)
			mu.Unlock()
			_, _ = w.Write([]byte("<html><body>usage for " + val + "</body></html>"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	headless := []string{"--headless=new", "--dump-dom"}
	run := func(name, path string) {
		t.Helper()
		_, proc, err := s.OpenAccount(name, OpenOptions{URL: srv.URL + path, ExtraArgs: headless})
		must(t, err)
		must(t, proc.Wait())
	}

	// Sign in two accounts in separate throwaway profiles.
	run("acct-one", "/signin?as=acct-one")
	run("acct-two", "/signin?as=acct-two")

	// Restart both profiles and confirm each kept its own sign-in.
	run("acct-one", "/usage")
	run("acct-two", "/usage")
	// An alias of the triple account reuses acct-one's profile and sign-in.
	run("acct-one-b", "/usage")

	mu.Lock()
	got := slices.Clone(usageCookies)
	mu.Unlock()
	want := []string{"acct-one", "acct-two", "acct-one"}
	if !slices.Equal(got, want) {
		t.Fatalf("cookies across restarts = %q, want %q", got, want)
	}
}
