package codexpool

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/nklisch/peeragent/internal/accountpool"
	"github.com/nklisch/peeragent/internal/testsupport/fakecodex"
)

func resetPool(t *testing.T) Store {
	t.Helper()
	fakecodex.Install(t)
	t.Setenv("FAKE_CODEX_EMAIL", "sample@example.invalid")
	s := New(t.TempDir())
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
			port := JobPort{Store: New(s.Root)}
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

func TestOneAccountsErrorDoesNotHideAnotherThatRefilled(t *testing.T) {
	s := resetPool(t)
	ctx := context.Background()
	t.Setenv("FAKE_CODEX_EMAIL", "second@example.invalid")
	if _, err := s.Add(ctx, SignInIO{}, AddOptions{Name: "second"}); err != nil {
		t.Fatal(err)
	}
	spent := filepath.Join(s.AccountDir("second"), "fake-spent")
	marker(t, s, "fake-spent")
	if err := os.WriteFile(spent, []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"primary", "second"} {
		if err := s.Refresh(ctx, name); err != nil {
			t.Fatal(err)
		}
	}
	marker(t, s, "fake-failed")
	// Both spent and one unreadable: the pool's own refusal, which says when it is back, and no error.
	if _, refusal, err := (JobPort{Store: s}).Next(ctx, accountpool.Ask{Job: "none", Model: "luna"}); err != nil || refusal == nil {
		t.Fatal("no refusal of the pool", refusal, err)
	}
	if err := os.Remove(spent); err != nil {
		t.Fatal(err)
	}
	target, refusal, err := (JobPort{Store: s}).Next(ctx, accountpool.Ask{Job: "refilled", Model: "luna"})
	if err != nil || refusal != nil || target.Name != "second" {
		t.Fatal("the refilled account was not taken", target.Name, refusal, err)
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
	if err := s.RefreshAndApplyPlan(ctx, "primary"); err != nil {
		t.Fatal(err)
	}
	status, err := s.Snapshot(time.Now())
	if err != nil || len(status.ResetEvents) != 1 || !strings.Contains(status.ResetEvents[0].Text, "rc_1") {
		t.Fatal("missing reset at configured stop", err)
	}
}

func TestScheduledReset(t *testing.T) {
	for _, tc := range []string{"at time", "earlier stop", "cancel time", "unmark", "retry", "expired"} {
		t.Run(tc, func(t *testing.T) {
			s := resetPool(t)
			ctx := t.Context()
			started := time.Now().UTC()
			at := started.Add(time.Hour)
			if err := s.ScheduleReset("primary", "rc_2", true, at); err != nil {
				t.Fatal(err)
			}
			s = New(s.Root)
			check := func(want string) {
				t.Helper()
				if err := s.RunDueResets(ctx, started); err != nil {
					t.Fatal(err)
				}
				data, err := os.ReadFile(filepath.Join(s.AccountDir("primary"), "fake-reset-consumed"))
				if want == "" {
					if !os.IsNotExist(err) {
						t.Fatal("credit spent unexpectedly")
					}
					return
				}
				if err != nil || string(data) != "rc_2" {
					t.Fatal("wrong credit", err)
				}
				status, err := s.Snapshot(time.Now())
				if err != nil || len(status.ResetEvents) != 1 || !strings.Contains(status.ResetEvents[0].Text, want) || len(status.Accounts[0].ScheduledResets) != 0 || len(status.Accounts[0].PlannedResets) != 0 {
					t.Fatal("unexpected reset history or stale consent", err)
				}
			}
			check("")
			switch tc {
			case "earlier stop":
				marker(t, s, "fake-spent")
				if err := s.RefreshAndApplyPlan(ctx, "primary"); err != nil {
					t.Fatal(err)
				}
				check("at the usage limit")
				return
			case "cancel time":
				if err := s.ScheduleReset("primary", "rc_2", false, time.Time{}); err != nil {
					t.Fatal(err)
				}
			case "unmark":
				if err := s.PlanReset("primary", "rc_2", false); err != nil {
					t.Fatal(err)
				}
			}
			// Advance the persisted deadline without sleeping through a real window.
			if err := s.Update(started, func(cfg *Config, _ *State) ([]Event, error) {
				a := cfg.Accounts[0]
				p, ok := a.ScheduledResets["rc_2"]
				if tc == "cancel time" || tc == "unmark" {
					if ok || a.PlannedResets["rc_2"] != (tc == "cancel time") {
						t.Fatal("wrong consent after cancelling")
					}
					return nil, nil
				}
				if !ok || !p.At.Equal(at) {
					t.Fatal("schedule did not survive reopening")
				}
				p.At = time.Now().UTC()
				if tc == "expired" {
					p.At = started.Add(-time.Hour)
					p.ExpiresAt = started
				}
				a.ScheduledResets["rc_2"] = p
				return nil, nil
			}); err != nil {
				t.Fatal(err)
			}
			switch tc {
			case "at time":
				check("before expiry")
			case "retry":
				path := marker(t, s, "fake-reset-failed")
				check("")
				status, err := s.Snapshot(time.Now())
				if err != nil || len(status.ResetEvents) != 1 || !strings.Contains(status.ResetEvents[0].Text, "failed") || status.Accounts[0].ScheduledResets["rc_2"].Failure == "" {
					t.Fatal("missing failure", err)
				}
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				check("")
				if err := s.Update(started, func(cfg *Config, _ *State) ([]Event, error) {
					m := cfg.Accounts[0].ScheduledResets
					p := m["rc_2"]
					p.RetryAt = started
					m["rc_2"] = p
					return nil, nil
				}); err != nil {
					t.Fatal(err)
				}
				if err := s.RunDueResets(ctx, started); err != nil {
					t.Fatal(err)
				}
				status, err = s.Snapshot(time.Now())
				if err != nil || len(status.ResetEvents) != 2 || len(status.Accounts[0].ScheduledResets) != 0 || status.Accounts[0].ResetOptions.AvailableResets != 1 {
					t.Fatal("retry did not spend", err)
				}
			case "expired":
				check("")
				status, err := s.Snapshot(time.Now())
				if err != nil || len(status.ResetEvents) != 1 || !strings.Contains(status.ResetEvents[0].Text, "expired") {
					t.Fatal("missed deadline was silent", err)
				}
			default:
				check("")
			}
		})
	}
}

func TestManualResetClearsOnlyScheduleCodexUsed(t *testing.T) {
	s := resetPool(t)
	for _, id := range []string{"rc_1", "rc_2"} {
		if err := s.ScheduleReset("primary", id, true, time.Time{}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.ClaimReset(t.Context(), "primary", ""); err != nil {
		t.Fatal(err)
	}
	status, err := s.Snapshot(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	a := status.Accounts[0]
	if len(a.ScheduledResets) != 1 || a.ScheduledResets["rc_2"].At.IsZero() || a.PlannedResets["rc_1"] {
		t.Fatal("schedule did not follow the manual claim")
	}
}

func TestScheduledResetKeepsProviderOutcome(t *testing.T) {
	for outcome, want := range map[string]string{
		"noCredit":       "No reset credit available",
		"nothingToReset": "No eligible window to reset",
	} {
		t.Run(outcome, func(t *testing.T) {
			s := resetPool(t)
			t.Setenv("FAKE_CODEX_RESET_OUTCOME", outcome)
			now := s.now()
			if err := s.ScheduleReset("primary", "rc_2", true, now.Add(time.Hour)); err != nil {
				t.Fatal(err)
			}
			if err := s.Update(now, func(cfg *Config, _ *State) ([]Event, error) {
				plans := cfg.Accounts[0].ScheduledResets
				p := plans["rc_2"]
				p.At = now
				plans["rc_2"] = p
				return nil, nil
			}); err != nil {
				t.Fatal(err)
			}
			if err := s.RunDueResets(t.Context(), now); err != nil {
				t.Fatal(err)
			}
			status, err := s.Snapshot(now)
			if err != nil || len(status.ResetEvents) != 1 || !strings.Contains(status.ResetEvents[0].Text, want) ||
				!strings.Contains(status.Accounts[0].ScheduledResets["rc_2"].Failure, want) {
				t.Fatalf("missing %s outcome: %+v, %v", outcome, status.ResetEvents, err)
			}
		})
	}
}

func TestResetScheduleHasOneOwnerAndWakesAtDeadline(t *testing.T) {
	s := resetPool(t)
	synctest.Test(t, func(t *testing.T) {
		// A pool lock acquisition changes its revision even on a read.
		revision := func() string {
			data, err := os.ReadFile(filepath.Join(s.Root, "pool.lock.guard"))
			if err != nil {
				t.Fatal(err)
			}
			return string(data)
		}
		stop := s.StartResetSchedule(t.Context(), t.Errorf)
		synctest.Wait()
		idle := revision()
		defer s.StartResetSchedule(t.Context(), t.Errorf)()
		time.Sleep(time.Minute)
		synctest.Wait()
		stop()
		if revision() != idle {
			t.Fatal("services kept locking an unchanged pool")
		}
		// The other service must pick up edits after the owner stops.
		// An expiring retry wakes at expiry, between configuration checks.
		now := s.now()
		expiry := now.Add(5 * time.Second)
		if err := s.Update(now, func(cfg *Config, _ *State) ([]Event, error) {
			cfg.Accounts[0].PlannedResets = map[string]bool{"rc_2": true}
			cfg.Accounts[0].ScheduledResets = map[string]accountpool.ResetSchedule{
				"rc_2": {At: now, RetryAt: now.Add(time.Minute), ExpiresAt: expiry},
			}
			return nil, nil
		}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(expiry.Sub(now))
		synctest.Wait()
		events, err := s.Events()
		if err != nil || len(events) == 0 || !strings.Contains(events[len(events)-1].Text, "expired") {
			t.Fatalf("expiry missed after takeover: %+v %v", events, err)
		}
	})
}
