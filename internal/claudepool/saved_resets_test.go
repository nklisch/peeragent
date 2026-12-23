package claudepool

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nklisch/peeragent/internal/accountpool"
)

func TestSavedResetsAreReadKeptAndNeverClaimed(t *testing.T) {
	s := Store{accountpool.Store{Root: filepath.Join(t.TempDir(), "pool"), Spec: spec}}
	now := time.Now().UTC().Truncate(time.Second)
	must(t, s.Update(now, func(cfg *accountpool.Config, _ *accountpool.State) ([]accountpool.Event, error) {
		cfg.Accounts = []accountpool.Account{{Name: "blue", Enabled: true, Automatic: true}, {Name: "gray", Enabled: true}}
		return nil, nil
	}))
	login := savedLogin{Access: "blue-access", Refresh: "blue-refresh", Expires: now.Add(time.Hour).UnixMilli()}
	must(t, os.MkdirAll(s.ManagedAccountDir("blue"), 0700))
	must(t, writeRecord(filepath.Join(s.ManagedAccountDir("blue"), credentials), login.native("max")))

	soon, later := now.Add(48*time.Hour), now.Add(70*24*time.Hour)
	status, reply := 200, `{"five_hour":null,"cedar_ember":{"eligible":true,"grants":[
		{"id":"grant-later","label":"Fable reset","type":"full","resets_left":2,"resets_total":2,"ends_at":"`+later.Format(time.RFC3339)+`","clears":["seven_day_overage_included"]},
		{"id":"grant-soon","label":"One full reset","type":"weekly","resets_left":1,"resets_total":1,"ends_at":"`+soon.Format(time.RFC3339)+`","clears":["seven_day"]},
		{"id":"grant-old","type":"weekly","resets_left":1,"ends_at":"`+now.Add(-time.Hour).Format(time.RFC3339)+`"},
		{"id":"grant-spent","type":"weekly","resets_left":0,"resets_total":1}]}}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.Path != "/api/oauth/usage" || r.URL.Query().Get("cedar_ember") != "1" ||
			r.Header.Get("Authorization") != "Bearer blue-access" || !strings.HasPrefix(r.UserAgent(), "claude-cli/") {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		w.Header().Set("Retry-After", "2400")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(reply))
	}))
	defer server.Close()
	real := savedResetsURL
	savedResetsURL = server.URL + strings.TrimPrefix(real, "https://api.anthropic.com")
	defer func() { savedResetsURL = real }()

	account := func() Account {
		v, err := s.Snapshot(time.Now().UTC())
		must(t, err)
		s.AddSavedResets(&v, time.Now().UTC())
		if v.Accounts[1].SavedResets != nil {
			t.Fatal("an account never asked must not report an answer")
		}
		return v.Accounts[0]
	}
	if !account().SavedResetsDue(now) {
		t.Fatal("an account never asked must be due")
	}
	if ok, err := s.ReadSavedResets(context.Background(), "blue"); !ok || err != nil {
		t.Fatal(ok, err)
	}
	check := func(a Account) {
		t.Helper()
		r := a.SavedResets
		if r == nil || len(r.Resets) != 2 || r.Resets[0].Left != 1 || !r.Resets[0].ExpiresAt.Equal(soon) || r.Resets[1].Left != 2 || !r.Resets[1].ExpiresAt.Equal(later) {
			t.Fatalf("%+v", r)
		}
	}
	a := account()
	check(a)
	if a.SavedResets.Failed || a.SavedResetsDue(time.Now()) || !a.SavedResetsDue(time.Now().Add(savedResetsEvery)) {
		t.Fatalf("%+v", a.SavedResets)
	}
	if raw, err := privateRead(s.Path(savedResetsFile)); err != nil || strings.Contains(string(raw), "grant-") || strings.Contains(string(raw), "access") {
		t.Fatal("the saved file must hold no grant ID or token", err)
	}

	// An asked-for wait and an unrecognized client keep the last answer.
	status = 429
	if ok, err := s.ReadSavedResets(context.Background(), "blue"); ok || err == nil {
		t.Fatal(ok, err)
	}
	a = account()
	check(a)
	if !a.SavedResets.Failed || a.SavedResetsDue(time.Now().Add(39*time.Minute)) || a.SignIn != "signed_in" || !a.UsageRetryAt.IsZero() {
		t.Fatalf("%+v", a)
	}
	status, reply = 200, `{"cedar_ember":{"eligible":false,"ineligible_reason":"surface","grants":[]}}`
	if ok, _ := s.ReadSavedResets(context.Background(), "blue"); ok {
		t.Fatal("an unrecognized client is no answer")
	}
	check(account())

	// A real "none" clears them.
	reply = `{"cedar_ember":{"eligible":false,"ineligible_reason":"plan","grants":[]}}`
	if ok, err := s.ReadSavedResets(context.Background(), "blue"); !ok || err != nil {
		t.Fatal(ok, err)
	}
	if r := account().SavedResets; r.Failed || r.ReadAt.IsZero() || len(r.Resets) != 0 {
		t.Fatalf("%+v", r)
	}
}

func TestLoginClearedByClaudeCodeNeedsSignIn(t *testing.T) {
	s := Store{accountpool.Store{Root: filepath.Join(t.TempDir(), "pool"), Spec: spec}}
	now := time.Now().UTC()
	must(t, s.Update(now, func(cfg *accountpool.Config, _ *accountpool.State) ([]accountpool.Event, error) {
		cfg.Accounts = []accountpool.Account{{Name: "blue", Enabled: true}, {Name: "gray", Enabled: true}}
		return nil, nil
	}))
	for name, login := range map[string]savedLogin{"blue": {}, "gray": {Access: "gray-access"}} {
		must(t, os.MkdirAll(s.ManagedAccountDir(name), 0700))
		must(t, writeRecord(filepath.Join(s.ManagedAccountDir(name), credentials), login.native("max")))
	}
	if ok, err := s.ReadSavedResets(context.Background(), "blue"); ok || err == nil {
		t.Fatal(ok, err)
	}
	v, err := s.Snapshot(time.Now().UTC())
	must(t, err)
	if v.Accounts[0].SignIn != "needs_sign_in" || v.Accounts[0].Groups[0].State != "needs_sign_in" {
		t.Fatalf("%+v", v.Accounts[0].AccountStatus)
	}
	if v.Accounts[1].SignIn != "signed_in" || missingLogin(s.ManagedAccountDir("gray")) {
		t.Fatal("a login with an access token and no expiry is not signed out")
	}
}
