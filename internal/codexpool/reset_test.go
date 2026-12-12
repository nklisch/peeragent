package codexpool

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nklisch/peeragent/internal/accountpool"
	"github.com/nklisch/peeragent/internal/testsupport/fakecodex"
)

func resetPool(t *testing.T) Store {
	t.Helper()
	fakecodex.Install(t)
	t.Setenv("FAKE_CODEX_EMAIL", "sample@example.invalid")
	s := Store{Root: t.TempDir()}
	if _, err := s.Add(context.Background(), SignInIO{}, AddOptions{Name: "primary"}); err != nil {
		t.Fatal(err)
	}
	return s
}

func marker(t *testing.T, s Store, file string) string {
	t.Helper()
	path := filepath.Join(s.AccountDir("primary"), file)
	if err := os.WriteFile(path, []byte("1"), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestPlannedCreditAtAccountStop(t *testing.T) {
	for _, tc := range []struct {
		name    string
		planned []string
		want    string
	}{
		{"unmarked", nil, ""}, {"later marked", []string{"rc_1"}, "rc_1"}, {"both marked", []string{"rc_1", "rc_2"}, "rc_2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := resetPool(t)
			ctx := context.Background()
			marker(t, s, "fake-spent")
			if err := s.Refresh(ctx, "primary"); err != nil {
				t.Fatal(err)
			}
			if err := s.PlanReset("primary", "unknown", true); err == nil {
				t.Fatal("accepted unknown credit")
			}
			if err := s.PlanReset("primary", "rc_2", true); err != nil {
				t.Fatal(err)
			}
			if err := s.PlanReset("primary", "rc_2", false); err != nil {
				t.Fatal(err)
			}
			for _, id := range tc.planned {
				if err := s.PlanReset("primary", id, true); err != nil {
					t.Fatal(err)
				}
			}
			port := JobPort{Store: Store{Root: s.Root}}
			target, refusal, err := port.Next(ctx, accountpool.Ask{Job: "job-7", Model: "luna", Tried: []string{"primary"}})
			if err != nil {
				t.Fatal(err)
			}
			data, readErr := os.ReadFile(filepath.Join(s.AccountDir("primary"), "fake-reset-consumed"))
			if tc.want == "" {
				if refusal == nil || refusal.Kind != accountpool.KindQuota || !os.IsNotExist(readErr) {
					t.Fatal("unmarked credit spent or job incorrectly routed")
				}
				return
			}
			if string(data) != tc.want || refusal != nil || target.Name != "primary" {
				t.Fatalf("wrong reset or routing: %s, %v", data, refusal)
			}
			status, err := s.Snapshot(time.Now())
			if err != nil || len(status.ResetEvents) != 1 || status.ResetEvents[0].Job != "job-7" || !strings.Contains(status.ResetEvents[0].Text, tc.want) || status.ResetEvents[0].At.IsZero() {
				t.Fatal("missing automatic reset event", err)
			}
			a := status.Accounts[0]
			if a.PlannedResets[tc.want] || a.ResetOptions.AvailableResets != 1 || a.Groups[0].State != "ready" {
				t.Fatal("stale credit or usage")
			}
		})
	}
}

func TestExternalResetBeforeRefusal(t *testing.T) {
	s := resetPool(t)
	ctx := context.Background()
	spent := marker(t, s, "fake-spent")
	if err := s.Refresh(ctx, "primary"); err != nil {
		t.Fatal(err)
	}
	if err := s.PlanReset("primary", "rc_1", true); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(spent); err != nil {
		t.Fatal(err)
	}
	target, refusal, err := (JobPort{Store: s}).Next(ctx, accountpool.Ask{Job: "external", Model: "luna"})
	if err != nil || refusal != nil || target.Name != "primary" {
		t.Fatal("fresh usage did not restore routing", err)
	}
	if _, err = os.Stat(filepath.Join(s.AccountDir("primary"), "fake-reset-consumed")); !os.IsNotExist(err) {
		t.Fatal("spent credit after external reset")
	}
}

func TestUsageRenewalAndFailures(t *testing.T) {
	s := resetPool(t)
	ctx := context.Background()
	marker(t, s, "fake-unauthorized")
	if err := s.Refresh(ctx, "primary"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(s.AccountDir("primary"), "fake-renewed")); err != nil {
		t.Fatal("no proactive renewal")
	}
	marker(t, s, "fake-failed")
	if err := s.Refresh(ctx, "primary"); err == nil {
		t.Fatal("failed read passed")
	}
	status, err := s.Snapshot(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	a := status.Accounts[0]
	if a.SignIn != "signed_in" || a.UsageFailedAt.IsZero() || a.Groups[0].Quota != nil || a.ResetOptions != nil {
		t.Fatal("failed usage still shown or signed out")
	}
	marker(t, s, "fake-revoked")
	if err := s.Refresh(ctx, "primary"); err == nil {
		t.Fatal("permanent authorization failure passed")
	}
	status, err = s.Snapshot(time.Now())
	if err != nil || status.Accounts[0].SignIn != "needs_sign_in" {
		t.Fatal("unrenewable login did not require sign-in", err)
	}
}

func TestFreshWeekStartsWhenOnlyStartedAccountIsSpent(t *testing.T) {
	s := resetPool(t)
	ctx := context.Background()
	now := time.Now().UTC()
	if err := s.Update(now, func(cfg *Config, st *State) ([]Event, error) {
		cfg.Accounts = append(cfg.Accounts, Account{Name: "fresh", Enabled: true, Automatic: true})
		*st = ApplyQuota(*st, "fresh", Readings{Groups: map[string]GroupQuota{"codex": {Windows: []Window{{Window: "weekly", Fraction: 1, ResetAt: now.Add(7 * 24 * time.Hour)}}}}}, QuotaFromProbe, now)
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}
	status, err := s.Snapshot(now)
	if err != nil || status.Groups[0].Waiting != 1 || status.Orders[0].Entries[1].Reason != "waiting for its slot" {
		t.Fatal("lost stagger while primary has room", err)
	}
	marker(t, s, "fake-spent")
	if err := s.Refresh(ctx, "primary"); err != nil {
		t.Fatal(err)
	}
	now = time.Now().UTC()
	status, err = s.Snapshot(now)
	if err != nil || status.Orders[0].Entries[0].Name != "fresh" || status.Groups[0].Waiting != 0 || status.Groups[0].Ready != 1 || !status.Groups[0].FirstBack.Equal(status.Now) {
		t.Fatal("status still waiting", err)
	}
	cfg, st, err := s.Load()
	if err != nil {
		t.Fatal(err)
	}
	plan := PlanGroup(cfg, st, "codex", now)
	if plan.NextPrime == nil || !plan.NextPrime.DueNow || plan.NextPrime.Account != "fresh" || !accountpool.PrimeDue(Spec, cfg, st, "fresh", "codex", now) {
		t.Fatal("plan or priming still waiting")
	}
	target, refusal, err := (JobPort{Store: s}).Next(ctx, accountpool.Ask{Job: "hand-off", Model: "luna", Tried: []string{"primary"}})
	if err != nil || refusal != nil || target.Name != "fresh" {
		t.Fatal("did not release fresh account", err, refusal)
	}
	if _, err = os.Stat(filepath.Join(s.AccountDir("primary"), "fake-reset-consumed")); !os.IsNotExist(err) {
		t.Fatal("used an unmarked credit")
	}
}

func TestConcurrentRefusalsShareOneReset(t *testing.T) {
	s := resetPool(t)
	ctx := context.Background()
	marker(t, s, "fake-spent")
	if err := s.Refresh(ctx, "primary"); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"rc_1", "rc_2"} {
		if err := s.PlanReset("primary", id, true); err != nil {
			t.Fatal(err)
		}
	}
	done := make(chan bool, 2)
	for _, job := range []string{"one", "two"} {
		go func() {
			target, refusal, err := (JobPort{Store: s}).Next(ctx, accountpool.Ask{Job: job, Model: "luna"})
			done <- err == nil && refusal == nil && target.Name == "primary"
		}()
	}
	for range 2 {
		if !<-done {
			t.Error("a waiting job was refused")
		}
	}
	status, err := s.Snapshot(time.Now())
	if err != nil || len(status.ResetEvents) != 1 || !status.Accounts[0].PlannedResets["rc_1"] {
		t.Fatal("expected a single reset and one remaining mark", err)
	}
}

func TestPageReadsSpentAndOfferedCreditsWithinSeconds(t *testing.T) {
	now := time.Now()
	last := now.Add(-6 * time.Second)
	if !PageReadDue(last, nil, true, false, now) || !PageReadDue(last, &ResetOptions{AvailableResets: 1}, false, false, now) || !PageReadDue(last, nil, false, true, now) || PageReadDue(now, nil, true, false, now) {
		t.Fatal("incorrect refresh interval")
	}
}

func TestSpendOrderAcrossPlannedReset(t *testing.T) {
	s := resetPool(t)
	ctx := context.Background()
	now := time.Now().UTC()
	if err := s.Update(now, func(cfg *Config, st *State) ([]Event, error) {
		// The primary week resets in five days. Its credit expires in two.
		cfg.Accounts = append(cfg.Accounts, Account{Name: "other", Priority: -1, Enabled: true, Automatic: true})
		*st = ApplyQuota(*st, "other", Readings{Groups: map[string]GroupQuota{"codex": {Windows: []Window{{Window: "weekly", Fraction: .6, ResetAt: now.Add(3 * 24 * time.Hour)}}}}}, QuotaFromProbe, now)
		cfg.Accounts = append(cfg.Accounts, Account{Name: "third", Enabled: true, Automatic: true})
		*st = ApplyQuota(*st, "third", Readings{Groups: map[string]GroupQuota{"codex": {Windows: []Window{{Window: "weekly", Fraction: .7, ResetAt: now.Add(4 * 24 * time.Hour)}}}}}, QuotaFromProbe, now)
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}
	port := JobPort{Store: s}
	next := func(want string) {
		t.Helper()
		target, refusal, err := port.Next(ctx, accountpool.Ask{Job: "credit-order", Model: "luna"})
		if err != nil || refusal != nil || target.Name != want {
			t.Fatalf("wanted %s, got %s (%v, %v)", want, target.Name, err, refusal)
		}
	}
	checkOrder := func(want string) {
		t.Helper()
		status, err := s.Snapshot(time.Now())
		if err != nil {
			t.Fatal(err)
		}
		cfg, st, err := s.Load()
		if err != nil {
			t.Fatal(err)
		}
		var tried []string
		for _, place := range status.Orders[0].Entries {
			got := Choose(cfg, st, Request{Model: "luna", Tried: tried}, status.Now)
			if got.Account != place.Name {
				t.Fatalf("chooser picked %s, plan says %s", got.Account, place.Name)
			}
			tried = append(tried, place.Name)
		}
		if strings.Join(tried, ",") != want {
			t.Fatalf("got %v, want %s", tried, want)
		}
	}
	checkOrder("other,third,primary")
	next("other")
	if err := s.PlanReset("primary", "rc_2", true); err != nil {
		t.Fatal(err)
	}
	next("primary")
	checkOrder("primary,other,third")
	status, err := s.Snapshot(time.Now())
	if err != nil || status.Accounts[0].Groups[0].FirstByCredit.IsZero() || status.Groups[0].Ready != 3 {
		t.Fatal("missing credit priority explanation", err)
	}
	marker(t, s, "fake-spent")
	if err := port.Record(ctx, "primary", "luna", Outcome{Kind: accountpool.KindQuota, ResetsAt: now.Add(5 * 24 * time.Hour), ResetFrom: accountpool.ResetFromStop}); err != nil {
		t.Fatal(err)
	}
	next("other")
	checkOrder("other,third,primary")
	status, err = s.Snapshot(time.Now())
	if err != nil || len(status.ResetEvents) != 1 || status.ResetEvents[0].Job != "credit-order" || !status.Accounts[0].Groups[0].FirstByCredit.IsZero() {
		t.Fatalf("reset events %d, lead %t, planned %d, state %s, error %v", len(status.ResetEvents), !status.Accounts[0].Groups[0].FirstByCredit.IsZero(), len(status.Accounts[0].PlannedResets), status.Accounts[0].Groups[0].State, err)
	}
	if status.Accounts[0].ResetOptions.AvailableResets != 1 || len(status.Accounts[0].PlannedResets) != 0 {
		t.Fatal("wrong remaining credits")
	}
	for _, w := range status.Accounts[0].Groups[0].Quota.Windows {
		if w.Window == "weekly" && w.ResetAt.After(now.Add(6*24*time.Hour)) {
			return
		}
	}
	t.Fatal("reset did not move the weekly date out")
}

func TestRefreshAtConfiguredStopUsesMarkedCredit(t *testing.T) {
	s := resetPool(t)
	ctx := context.Background()
	if err := s.PlanReset("primary", "rc_1", true); err != nil {
		t.Fatal(err)
	}
	if err := s.Update(time.Now(), func(cfg *Config, st *State) ([]Event, error) {
		stop := 17
		cfg.Accounts[0].Thresholds = &Thresholds{StopWeekly: &stop}
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.Refresh(ctx, "primary"); err != nil {
		t.Fatal(err)
	}
	status, err := s.Snapshot(time.Now())
	if err != nil || len(status.ResetEvents) != 1 || !strings.Contains(status.ResetEvents[0].Text, "rc_1") {
		t.Fatal("missing reset at configured stop", err)
	}
}
