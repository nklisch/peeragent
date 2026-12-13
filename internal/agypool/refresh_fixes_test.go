package agypool

import (
	"context"
	"errors"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nklisch/peeragent/internal/accountpool"
	"github.com/nklisch/peeragent/internal/gemini"
)

// Finding 3: Refresh, Test, and SignIn share a per-account reservation in both
// orders, while Test remains a recovery path for a lapsed sign-in.
func TestAccountReservationAcrossRefreshTestAndSignIn(t *testing.T) {
	if !QuotaReadable() {
		t.Skip("quota is read on Linux only")
	}
	seam(t, &runningJobs, func() (map[string][]RunningJob, error) { return map[string][]RunningJob{}, nil })

	t.Run("refresh blocks test and sign-in", func(t *testing.T) {
		store := onlyA(t)
		started := make(chan struct{})
		release := make(chan struct{})
		var calls atomic.Int32
		seam(t, &probeAgy, func(ctx context.Context, _ string, during func(context.Context, int)) gemini.Outcome {
			calls.Add(1)
			close(started)
			<-release
			if during != nil {
				during(ctx, 1)
			}
			return gemini.Outcome{Kind: gemini.KindSuccess}
		})
		seam(t, &readAgyQuota, func(context.Context, int) (Readings, error) {
			return reading(0.8, time.Now().UTC().Add(time.Hour), time.Now().UTC()), nil
		})
		done := make(chan error, 1)
		go func() {
			_, err := store.Refresh(t.Context(), "a")
			done <- err
		}()
		<-started
		if _, err := store.Test(t.Context(), "a"); err == nil || !strings.Contains(err.Error(), "already running") {
			t.Fatalf("expected Test refused while Refresh running, got %v", err)
		}
		if _, err := store.SignIn(t.Context(), "a", SignInIO{}); err == nil || !strings.Contains(err.Error(), "already running") {
			t.Fatalf("expected SignIn refused while Refresh running, got %v", err)
		}
		close(release)
		if err := <-done; err != nil {
			t.Fatalf("Refresh failed: %v", err)
		}
		if calls.Load() != 1 {
			t.Fatalf("expected 1 provider call, got %d", calls.Load())
		}
	})

	t.Run("test blocks refresh and recovers lapsed sign-in", func(t *testing.T) {
		store := onlyA(t)
		now := time.Now().UTC()
		if err := store.Update(now, func(_ *Config, st *State) ([]Event, error) {
			*st = st.Clone()
			a := st.Account("a")
			a.NeedsSignIn = now
			st.Accounts["a"] = a
			return nil, nil
		}); err != nil {
			t.Fatal(err)
		}
		started := make(chan struct{})
		release := make(chan struct{})
		var calls atomic.Int32
		seam(t, &probeAgy, func(ctx context.Context, _ string, during func(context.Context, int)) gemini.Outcome {
			calls.Add(1)
			close(started)
			<-release
			if during != nil {
				during(ctx, 1)
			}
			return gemini.Outcome{Kind: gemini.KindSuccess, Message: "signed in"}
		})
		seam(t, &readAgyQuota, func(context.Context, int) (Readings, error) {
			return reading(0.9, now.Add(time.Hour), now), nil
		})
		done := make(chan error, 1)
		go func() {
			_, err := store.Test(t.Context(), "a")
			done <- err
		}()
		<-started
		if _, err := store.Refresh(t.Context(), "a"); err == nil || !strings.Contains(err.Error(), "needs sign-in") && !strings.Contains(err.Error(), "already running") {
			t.Fatalf("expected Refresh refused while Test running, got %v", err)
		}
		close(release)
		if err := <-done; err != nil {
			t.Fatalf("Test failed on lapsed account: %v", err)
		}
		if calls.Load() != 1 {
			t.Fatalf("expected 1 provider call, got %d", calls.Load())
		}
		_, st, _ := store.Load()
		if st.Account("a").SignInBlocked() {
			t.Fatal("Test did not recover lapsed sign-in")
		}
	})
}

// Finding 5: Priming stops when the shared probe receives a busy response and
// invokes the priming runner zero times while recording usage retry backoff.
func TestPrimingStopsOnBusyProbe(t *testing.T) {
	if !QuotaReadable() {
		t.Skip("quota is read on Linux only")
	}
	store := onlyA(t)
	seam(t, &runningJobs, func() (map[string][]RunningJob, error) { return map[string][]RunningJob{}, nil })
	seam(t, &probeAgy, func(context.Context, string, func(context.Context, int)) gemini.Outcome {
		return gemini.Outcome{Kind: gemini.KindBusy, Message: "service busy", RetryDelay: 90 * time.Second}
	})
	var primeCalls atomic.Int32
	_, ran, err := store.PrimeNext(t.Context(), gemini.QuotaGroupGemini, nil, store.ProbeQuotaFor, func(context.Context, string, string) error {
		primeCalls.Add(1)
		return nil
	})
	var waitErr *accountpool.UsageWaitError
	if !errors.As(err, &waitErr) {
		t.Fatalf("expected UsageWaitError from PrimeNext, got ran=%v err=%v", ran, err)
	}
	if primeCalls.Load() != 0 {
		t.Fatalf("priming runner called %d times after busy probe, want 0", primeCalls.Load())
	}
	_, st, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	acc := st.Account("a")
	if !acc.UsageWaiting(time.Now().UTC()) || time.Until(acc.UsageRetryAt) < 80*time.Second {
		t.Fatalf("expected ~90s UsageRetryAt, got %v", acc.UsageRetryAt)
	}
	if acc.Cooling(time.Now().UTC()) {
		t.Fatal("usage busy probe put account into job cooldown")
	}
}

// Finding 11: Quota-endpoint HTTP 429 ends after 1 request, honors Retry-After,
// reports when to retry, and leaves job availability intact.
func TestQuotaEndpoint429StopsAfterOneRequest(t *testing.T) {
	if !QuotaReadable() {
		t.Skip("quota is read on Linux only")
	}
	var hits atomic.Int32
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Retry-After", "90")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"message":"rate limited"}`))
	})}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()
	port := ln.Addr().(*net.TCPAddr).Port

	store := onlyA(t)
	seam(t, &runningJobs, func() (map[string][]RunningJob, error) { return map[string][]RunningJob{}, nil })
	seam(t, &readAgyQuota, func(ctx context.Context, _ int) (Readings, error) {
		return readStatus(ctx, []int{port})
	})
	seam(t, &probeAgy, func(ctx context.Context, _ string, during func(context.Context, int)) gemini.Outcome {
		if during != nil {
			during(ctx, 1)
		}
		return gemini.Outcome{Kind: gemini.KindSuccess}
	})

	_, err = store.Refresh(t.Context(), "a")
	var waitErr *accountpool.UsageWaitError
	if !errors.As(err, &waitErr) {
		t.Fatalf("expected UsageWaitError, got %v", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("expected exactly 1 request to throttled endpoint, got %d", hits.Load())
	}
	if time.Until(waitErr.Until) < 80*time.Second {
		t.Fatalf("expected ~90s retry time, got %v", time.Until(waitErr.Until))
	}
	cfg, st, _ := store.Load()
	if st.Account("a").Cooling(time.Now().UTC()) {
		t.Fatal("quota endpoint 429 put account into job cooldown")
	}
	if d := Choose(cfg, st, Request{Model: neon}, time.Now().UTC()); d.Refusal != nil || d.Account != "a" {
		t.Fatalf("quota endpoint 429 blocked job selection: %+v", d)
	}
	// A second Refresh before the deadline makes 0 additional HTTP calls.
	_, err = store.Refresh(t.Context(), "a")
	if !errors.As(err, &waitErr) || hits.Load() != 1 {
		t.Fatalf("expected immediate wait without calling provider: hits=%d err=%v", hits.Load(), err)
	}
}

// Finding 12: An expired probe leaves a newer reservation intact and does not
// apply late sign-in failures over a newer owner.
func TestExpiredProbeLeavesNewerReservationIntact(t *testing.T) {
	if !QuotaReadable() {
		t.Skip("quota is read on Linux only")
	}
	store := onlyA(t)
	now := time.Now().UTC()
	var newer accountpool.Reservation
	if err := store.Update(now, func(_ *Config, st *State) ([]Event, error) {
		*st, newer = accountpool.ReserveProbe(*st, "a", now.Add(time.Minute))
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}

	// Case 1: reservation already expired before probeAgy starts.
	expired := accountpool.Reservation{Account: "a", Until: now.Add(-time.Second), Owner: "stale-owner"}
	_, err := store.runProbe(t.Context(), "a", expired)
	if !errors.Is(err, errProbeExpired) {
		t.Fatalf("expected errProbeExpired, got %v", err)
	}
	_, st, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if !st.Account("a").OwnsProbe(newer) {
		t.Fatalf("expired probe cleared newer reservation: %+v", st.Account("a"))
	}

	// Case 2: probe started with an older reservation, stalled until a newer
	// owner claimed the account, then returned KindSignIn.
	seam(t, &probeAgy, func(context.Context, string, func(context.Context, int)) gemini.Outcome {
		return gemini.Outcome{Kind: gemini.KindSignIn, Message: "stale sign-in error"}
	})
	oldLive := accountpool.Reservation{Account: "a", Until: now.Add(30 * time.Second), Owner: "old-owner"}
	_, err = store.runProbe(t.Context(), "a", oldLive)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	_, st, _ = store.Load()
	if !st.Account("a").OwnsProbe(newer) {
		t.Fatal("stale probe cleared newer reservation on completion")
	}
	if st.Account("a").SignInBlocked() {
		t.Fatal("stale probe applied sign-in failure over newer owner")
	}
}

// Finding 15: Known startup outcomes return safe specific messages; arbitrary
// provider stderr stays private and distinct from post-startup quota failures.
func TestStartupFailureMessagesAndPrivacy(t *testing.T) {
	if !QuotaReadable() {
		t.Skip("quota is read on Linux only")
	}
	seam(t, &runningJobs, func() (map[string][]RunningJob, error) { return map[string][]RunningJob{}, nil })

	t.Run("missing executable", func(t *testing.T) {
		store := onlyA(t)
		seam(t, &probeAgy, func(context.Context, string, func(context.Context, int)) gemini.Outcome {
			return gemini.Outcome{Kind: gemini.KindFailed, Cause: gemini.CauseMissingCLI, Message: "Antigravity CLI not found in PATH"}
		})
		_, err := store.Refresh(t.Context(), "a")
		if err == nil || !strings.Contains(err.Error(), "Antigravity CLI not found in PATH") {
			t.Fatalf("expected missing CLI message, got %v", err)
		}
	})

	t.Run("arbitrary provider error stays private", func(t *testing.T) {
		store := onlyA(t)
		seam(t, &probeAgy, func(context.Context, string, func(context.Context, int)) gemini.Outcome {
			return gemini.Outcome{Kind: gemini.KindFailed, Message: "SECRET_PROVIDER_DIAGNOSTIC_TOKEN"}
		})
		_, err := store.Refresh(t.Context(), "a")
		if err == nil || strings.Contains(err.Error(), "SECRET_PROVIDER_DIAGNOSTIC_TOKEN") || !strings.Contains(err.Error(), "could not open a session") {
			t.Fatalf("expected private safe startup error, got %v", err)
		}
	})

	t.Run("quota request failure after startup", func(t *testing.T) {
		store := onlyA(t)
		seam(t, &quotaLimits.up, 200*time.Millisecond)
		seam(t, &readAgyQuota, func(context.Context, int) (Readings, error) {
			return Readings{}, errors.New("http port 12345: answered 500")
		})
		seam(t, &probeAgy, func(ctx context.Context, _ string, during func(context.Context, int)) gemini.Outcome {
			if during != nil {
				during(ctx, 1)
			}
			return gemini.Outcome{Kind: gemini.KindSuccess}
		})
		_, err := store.Refresh(t.Context(), "a")
		if err == nil || strings.Contains(err.Error(), "could not open a session") || !strings.Contains(err.Error(), "answered 500") {
			t.Fatalf("expected post-startup quota error, got %v", err)
		}
	})
}
