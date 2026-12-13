package codexpool

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nklisch/peeragent/internal/accountpool"
	"github.com/nklisch/peeragent/internal/testsupport/fakecodex"
)

func countCodexCalls(t *testing.T, recordPath string) int {
	t.Helper()
	data, err := os.ReadFile(recordPath)
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if line != "" {
			n++
		}
	}
	return n
}

func waitForFile(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", path)
}

// Finding 1: First manual and idle reads after EnsureAdopted (nil state map),
// for both succeeding and failing reads.
func TestFirstReadAfterEnsureAdopted(t *testing.T) {
	for _, tc := range []struct {
		name string
		idle bool
		fail bool
	}{
		{"manual success", false, false},
		{"manual failure", false, true},
		{"idle success", true, false},
		{"idle failure", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fakecodex.Install(t)
			t.Setenv("FAKE_CODEX_EMAIL", "adopted@example.invalid")
			defaultHome := filepath.Join(t.TempDir(), "codex-home")
			if err := os.MkdirAll(defaultHome, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(defaultHome, "auth.json"), []byte(`{"fake":"ok"}`+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if tc.fail {
				if err := os.WriteFile(filepath.Join(defaultHome, "fake-failed"), []byte("1"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("CODEX_HOME", defaultHome)
			s := Store{Root: t.TempDir()}
			adopted, err := s.EnsureAdopted()
			if err != nil || !adopted {
				t.Fatalf("EnsureAdopted: adopted=%v err=%v", adopted, err)
			}
			if tc.idle {
				probed, err := s.ProbeQuota(t.Context(), DefaultAccountName)
				if !probed {
					t.Fatalf("expected idle probe to run, err=%v", err)
				}
				if tc.fail && err == nil {
					t.Fatal("expected idle read failure")
				}
				if !tc.fail && err != nil {
					t.Fatalf("unexpected idle read error: %v", err)
				}
			} else {
				err := s.Refresh(t.Context(), DefaultAccountName)
				if tc.fail && err == nil {
					t.Fatal("expected manual read failure")
				}
				if !tc.fail && err != nil {
					t.Fatalf("unexpected manual read error: %v", err)
				}
			}
		})
	}
}

// Finding 2: Canceling a read or hitting a rate limit keeps a spent account
// ineligible for the next job and preserves original freshness/deadlines.
func TestCanceledOrRateLimitedReadPreservesSpentRouting(t *testing.T) {
	t.Run("canceled", func(t *testing.T) {
		s := resetPool(t)
		marker(t, s, "fake-spent")
		if err := s.Refresh(t.Context(), "primary"); err != nil {
			t.Fatal(err)
		}
		_, beforeSt, err := s.Load()
		if err != nil {
			t.Fatal(err)
		}
		beforeQuota := beforeSt.Account("primary").Groups[QuotaGroupCodex].Quota
		beforeProbed := beforeSt.Account("primary").QuotaProbedAt

		gate := marker(t, s, "fake-gate")
		entered := filepath.Join(s.AccountDir("primary"), "fake-gate-entered")
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- s.Refresh(ctx, "primary") }()
		waitForFile(t, entered)
		cancel()
		_ = os.Remove(gate)
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}

		_, afterSt, err := s.Load()
		if err != nil {
			t.Fatal(err)
		}
		afterAcc := afterSt.Account("primary")
		if !afterAcc.UsageFailedAt.IsZero() {
			t.Fatal("canceled read should not record UsageFailedAt")
		}
		if !afterAcc.QuotaProbedAt.Equal(beforeProbed) {
			t.Fatal("canceled read changed QuotaProbedAt")
		}
		afterQuota := afterAcc.Groups[QuotaGroupCodex].Quota
		if afterQuota == nil || !afterQuota.ReadAt.Equal(beforeQuota.ReadAt) {
			t.Fatalf("canceled read altered quota: before=%+v after=%+v", beforeQuota, afterQuota)
		}
		_, refusal, err := (JobPort{Store: s}).Next(t.Context(), accountpool.Ask{Job: "j1", Model: "luna"})
		if err != nil || refusal == nil || refusal.Kind != accountpool.KindQuota {
			t.Fatalf("spent account became eligible after cancel: refusal=%+v err=%v", refusal, err)
		}
	})

	t.Run("rate limited", func(t *testing.T) {
		s := resetPool(t)
		marker(t, s, "fake-spent")
		if err := s.Refresh(t.Context(), "primary"); err != nil {
			t.Fatal(err)
		}
		_, beforeSt, err := s.Load()
		if err != nil {
			t.Fatal(err)
		}
		beforeProbed := beforeSt.Account("primary").QuotaProbedAt
		beforeReadAt := beforeSt.Account("primary").Groups[QuotaGroupCodex].Quota.ReadAt

		rlPath := filepath.Join(s.AccountDir("primary"), "fake-rate-limit")
		if err := os.WriteFile(rlPath, []byte(`{"code":429,"message":"Too many requests. Try again in 90 seconds."}`), 0o600); err != nil {
			t.Fatal(err)
		}
		err = s.Refresh(t.Context(), "primary")
		var waitErr *accountpool.UsageWaitError
		if !errors.As(err, &waitErr) {
			t.Fatalf("expected UsageWaitError, got %v", err)
		}
		status, err := s.Snapshot(time.Now().UTC())
		if err != nil {
			t.Fatal(err)
		}
		a := status.Accounts[0]
		if a.UsageFailedAt.IsZero() || a.ResetOptions != nil || a.Groups[0].Quota != nil {
			t.Fatalf("expected failed marker and hidden stale offers/quota in view, got %+v", a)
		}
		if a.Groups[0].State != "spent" {
			t.Fatalf("expected spent state preserved after 429, got %q", a.Groups[0].State)
		}
		cfg, st, err := s.Load()
		if err != nil {
			t.Fatal(err)
		}
		acc := st.Account("primary")
		if !acc.QuotaProbedAt.Equal(beforeProbed) {
			t.Fatal("failed read should not advance QuotaProbedAt")
		}
		if acc.Groups[QuotaGroupCodex].Quota == nil || !acc.Groups[QuotaGroupCodex].Quota.ReadAt.Equal(beforeReadAt) {
			t.Fatal("failed read did not preserve original quota freshness/deadlines")
		}
		d := Choose(cfg, st, Request{Model: "luna"}, time.Now().UTC())
		if d.Refusal == nil || d.Refusal.Kind != accountpool.KindQuota {
			t.Fatalf("Choose selected spent account after 429: %+v", d)
		}
	})
}

// Finding 9: Codex stores usage-read retry backoff, honors explicit delays and
// escalates unnamed delays without cooling jobs.
func TestRateLimitBackoffHonoredWithoutCoolingJobs(t *testing.T) {
	_, record := fakecodex.Install(t)
	t.Setenv("FAKE_CODEX_EMAIL", "wait@example.invalid")
	s := Store{Root: t.TempDir()}
	if _, err := s.Add(t.Context(), SignInIO{}, AddOptions{Name: "primary"}); err != nil {
		t.Fatal(err)
	}
	rlPath := filepath.Join(s.AccountDir("primary"), "fake-rate-limit")
	if err := os.WriteFile(rlPath, []byte(`{"code":429,"message":"Too many requests. Try again in 90 seconds."}`), 0o600); err != nil {
		t.Fatal(err)
	}
	beforeCalls := countCodexCalls(t, record)
	err := s.Refresh(t.Context(), "primary")
	var waitErr *accountpool.UsageWaitError
	if !errors.As(err, &waitErr) {
		t.Fatalf("expected UsageWaitError, got %v", err)
	}
	if time.Until(waitErr.Until) < 80*time.Second || time.Until(waitErr.Until) > 95*time.Second {
		t.Fatalf("expected ~90s retry deadline, got %v", time.Until(waitErr.Until))
	}
	afterFirst := countCodexCalls(t, record)
	if afterFirst != beforeCalls+1 {
		t.Fatalf("expected 1 codex call, got %d", afterFirst-beforeCalls)
	}
	// Account must remain available for jobs (not put into cooldown).
	cfg, st, err := s.Load()
	if err != nil {
		t.Fatal(err)
	}
	if st.Account("primary").Cooling(time.Now().UTC()) {
		t.Fatal("usage 429 put account into job cooldown")
	}
	if d := Choose(cfg, st, Request{Model: "luna"}, time.Now().UTC()); d.Refusal != nil || d.Account != "primary" {
		t.Fatalf("usage 429 blocked job selection: %+v", d)
	}

	// Immediate second manual Refresh is refused without calling codex.
	err = s.Refresh(t.Context(), "primary")
	if !errors.As(err, &waitErr) {
		t.Fatalf("expected UsageWaitError on second refresh, got %v", err)
	}
	if got := countCodexCalls(t, record); got != afterFirst {
		t.Fatalf("second refresh called codex during wait: %d -> %d", afterFirst, got)
	}

	// Idle ProbeQuota even with UsageFailedAt aged 6s must not retry before UsageRetryAt.
	if err := s.Update(time.Now().UTC(), func(_ *Config, st *State) ([]Event, error) {
		*st = st.Clone()
		a := st.Account("primary")
		a.UsageFailedAt = time.Now().UTC().Add(-6 * time.Second)
		st.Accounts["primary"] = a
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}
	if probed, err := s.ProbeQuota(t.Context(), "primary"); err != nil || probed {
		t.Fatalf("idle probe ran during usage backoff: probed=%v err=%v", probed, err)
	}
	if got := countCodexCalls(t, record); got != afterFirst {
		t.Fatalf("idle probe called codex during wait: %d -> %d", afterFirst, got)
	}

	// Just after the deadline expires, Refresh calls codex again.
	if err := os.Remove(rlPath); err != nil {
		t.Fatal(err)
	}
	if err := s.Update(time.Now().UTC(), func(_ *Config, st *State) ([]Event, error) {
		*st = st.Clone()
		a := st.Account("primary")
		a.UsageRetryAt = time.Now().UTC().Add(-time.Second)
		st.Accounts["primary"] = a
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.Refresh(t.Context(), "primary"); err != nil {
		t.Fatalf("refresh after deadline failed: %v", err)
	}
	if got := countCodexCalls(t, record); got != afterFirst+1 {
		t.Fatalf("expected 1 call after deadline, got %d", got-afterFirst)
	}
}

// Finding 10: A 429 wait message containing "401" returns wait and keeps the
// account signed in.
func TestWaitMessageContaining401PreservesSignIn(t *testing.T) {
	for _, tc := range []struct {
		name    string
		payload string
	}{
		{"explicit 429 code", `{"code":429,"message":"Too many requests. Try again in 401 seconds."}`},
		{"generic code with HTTP 429", `{"code":-1,"message":"HTTP 429 Too many requests. Try again in 401 seconds."}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := resetPool(t)
			rlPath := filepath.Join(s.AccountDir("primary"), "fake-rate-limit")
			if err := os.WriteFile(rlPath, []byte(tc.payload), 0o600); err != nil {
				t.Fatal(err)
			}
			err := s.Refresh(t.Context(), "primary")
			var waitErr *accountpool.UsageWaitError
			if !errors.As(err, &waitErr) {
				t.Fatalf("expected UsageWaitError, got %v", err)
			}
			if time.Until(waitErr.Until) < 390*time.Second || time.Until(waitErr.Until) > 410*time.Second {
				t.Fatalf("expected ~401s retry delay, got %v", time.Until(waitErr.Until))
			}
			status, err := s.Snapshot(time.Now().UTC())
			if err != nil {
				t.Fatal(err)
			}
			if status.Accounts[0].SignIn != "signed_in" {
				t.Fatalf("wait message signed out valid account: %q", status.Accounts[0].SignIn)
			}
		})
	}
}

// Finding 7: Cross-process usage serialization with two Store instances and a
// blocked provider.
func TestCrossProcessUsageSerialization(t *testing.T) {
	_, record := fakecodex.Install(t)
	t.Setenv("FAKE_CODEX_EMAIL", "cross@example.invalid")
	root := t.TempDir()
	pageStore := Store{Root: root}
	workerStore := Store{Root: root}
	if _, err := pageStore.Add(t.Context(), SignInIO{}, AddOptions{Name: "primary"}); err != nil {
		t.Fatal(err)
	}

	// Order 1: worker RefreshAfterJob holds reservation -> page Refresh reports active reader immediately.
	gate := marker(t, pageStore, "fake-gate")
	entered := filepath.Join(pageStore.AccountDir("primary"), "fake-gate-entered")
	before := countCodexCalls(t, record)
	workerDone := make(chan *Readings, 1)
	go func() { workerDone <- workerStore.RefreshAfterJob(t.Context(), "primary") }()
	waitForFile(t, entered)

	err := pageStore.Refresh(t.Context(), "primary")
	if err == nil || !strings.Contains(err.Error(), "already running") {
		t.Fatalf("expected already running from pageStore, got %v", err)
	}
	if err := os.Remove(gate); err != nil {
		t.Fatal(err)
	}
	if r := <-workerDone; r == nil {
		t.Fatal("worker RefreshAfterJob returned nil")
	}
	if got := countCodexCalls(t, record) - before; got != 1 {
		t.Fatalf("expected 1 codex start in order 1, got %d", got)
	}
	_ = os.Remove(entered)

	// Order 2: page Refresh holds reservation -> worker RefreshAfterJob waits and reuses its result.
	gate = marker(t, pageStore, "fake-gate")
	before = countCodexCalls(t, record)
	pageDone := make(chan error, 1)
	go func() { pageDone <- pageStore.Refresh(t.Context(), "primary") }()
	waitForFile(t, entered)

	workerDone = make(chan *Readings, 1)
	go func() { workerDone <- workerStore.RefreshAfterJob(t.Context(), "primary") }()
	time.Sleep(150 * time.Millisecond)
	if err := os.Remove(gate); err != nil {
		t.Fatal(err)
	}
	if err := <-pageDone; err != nil {
		t.Fatalf("pageStore.Refresh failed: %v", err)
	}
	if r := <-workerDone; r == nil {
		t.Fatal("workerStore.RefreshAfterJob did not reuse reading")
	}
	if got := countCodexCalls(t, record) - before; got != 1 {
		t.Fatalf("expected worker to reuse reading with 1 total codex start, got %d", got)
	}
}

// Finding 6: Manual Refresh is read-only; ProbeQuota (idle) applies planned credit.
func TestManualRefreshReadOnlyAndIdleAppliesPlan(t *testing.T) {
	s := resetPool(t)
	if err := s.PlanReset("primary", "rc_1", true); err != nil {
		t.Fatal(err)
	}
	marker(t, s, "fake-spent")
	if err := s.Refresh(t.Context(), "primary"); err != nil {
		t.Fatal(err)
	}
	status, err := s.Snapshot(time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	a := status.Accounts[0]
	if !a.PlannedResets["rc_1"] || len(a.ScheduledResets) != 0 {
		t.Fatalf("manual Refresh altered planned/scheduled resets: planned=%v scheduled=%v", a.PlannedResets, a.ScheduledResets)
	}
	if _, err := os.Stat(filepath.Join(s.AccountDir("primary"), "fake-reset-consumed")); !os.IsNotExist(err) {
		t.Fatal("manual Refresh consumed planned reset credit")
	}

	// Age timestamps so idle ProbeQuota is due, then verify exactly one automatic claim.
	old := time.Now().UTC().Add(-2 * time.Minute)
	if err := s.Update(time.Now().UTC(), func(_ *Config, st *State) ([]Event, error) {
		*st = st.Clone()
		acc := st.Account("primary")
		acc.QuotaProbedAt = old
		g := acc.Groups[QuotaGroupCodex]
		g.NewestRead = old
		acc.Groups[QuotaGroupCodex] = g
		st.Accounts["primary"] = acc
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}
	probed, err := s.ProbeQuota(t.Context(), "primary")
	if err != nil || !probed {
		t.Fatalf("idle ProbeQuota: probed=%v err=%v", probed, err)
	}
	data, err := os.ReadFile(filepath.Join(s.AccountDir("primary"), "fake-reset-consumed"))
	if err != nil || string(data) != "rc_1" {
		t.Fatalf("expected idle ProbeQuota to claim rc_1 once, got %q err=%v", data, err)
	}
	status, err = s.Snapshot(time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	if len(status.ResetEvents) != 1 {
		t.Fatalf("expected 1 reset event, got %d", len(status.ResetEvents))
	}
}
