package poolpage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/nklisch/peeragent/internal/agypool"
	"github.com/nklisch/peeragent/internal/gemini"
)

// The server's background primer runs due priming jobs without any browser
// polling, logs errors, backs off across 1m/10m/1h before giving up for the
// slot, and /api/pool exposes slots, waiting state, next priming, retry info,
// and failed priming jobs. Uses a throwaway job index (PEERAGENT_STATE_DIR).
func TestServerPrimerAndPoolViewShowStagger(t *testing.T) {
	if !agypool.QuotaReadable() {
		t.Skip("quota is read on Linux only")
	}
	t.Setenv("PEERAGENT_STATE_DIR", t.TempDir())
	store := agypool.Store{Root: t.TempDir()}
	base := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	slot := base.Add(agypool.WeekLength / 2) // 84h for 2 accounts

	if err := store.Update(base, func(cfg *agypool.Config, st *agypool.State) ([]agypool.Event, error) {
		cfg.Accounts = []agypool.Account{
			{Name: "a", Priority: 0, Enabled: true, Automatic: true},
			{Name: "b", Priority: 1, Enabled: true, Automatic: true},
		}
		*st = agypool.ApplyQuota(*st, "a", agypool.Readings{
			Groups: map[string]agypool.GroupQuota{
				gemini.QuotaGroupGemini: {Windows: []agypool.Window{
					{ID: "gemini-weekly", Window: "weekly", Fraction: 0.8, ResetAt: base.Add(agypool.WeekLength)},
					{ID: "gemini-5h", Window: "5h", Fraction: 0.9, ResetAt: base.Add(3 * time.Hour)},
				}},
				gemini.QuotaGroupNonGoogle: {Windows: []agypool.Window{
					{ID: "3p-weekly", Window: "weekly", Fraction: 0.7, ResetAt: base.Add(agypool.WeekLength)},
					{ID: "3p-5h", Window: "5h", Fraction: 0.9, ResetAt: base.Add(3 * time.Hour)},
				}},
			},
			At: base,
		}, agypool.QuotaFromProbe, base)
		*st = agypool.ApplyQuota(*st, "b", agypool.Readings{
			Groups: map[string]agypool.GroupQuota{
				gemini.QuotaGroupGemini: {Windows: []agypool.Window{
					{ID: "gemini-weekly", Window: "weekly", Fraction: 1, ResetAt: base.Add(agypool.WeekLength)},
					{ID: "gemini-5h", Window: "5h", Fraction: 1, ResetAt: base.Add(5 * time.Hour)},
				}},
				gemini.QuotaGroupNonGoogle: {Windows: []agypool.Window{
					{ID: "3p-weekly", Window: "weekly", Fraction: 1, ResetAt: base.Add(agypool.WeekLength)},
					{ID: "3p-5h", Window: "5h", Fraction: 1, ResetAt: base.Add(5 * time.Hour)},
				}},
			},
			At: base,
		}, agypool.QuotaFromProbe, base)
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	now := base.Add(time.Hour) // before slot
	var calls []string
	var logged []string

	srv, err := New(Options{
		Store: store,
		Now: func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return now
		},
		Log: func(format string, args ...any) {
			mu.Lock()
			logged = append(logged, fmt.Sprintf(format, args...))
			mu.Unlock()
		},
		PrimeInterval: 10 * time.Millisecond,
		Prime: func(_ context.Context, account, group string) error {
			mu.Lock()
			calls = append(calls, account+":"+group)
			mu.Unlock()
			if group == gemini.QuotaGroupNonGoogle {
				return errors.New("opus prime boom")
			}
			return nil
		},
	}, 4319)
	if err != nil {
		t.Fatal(err)
	}

	// Before slot: /api/pool shows b waiting for its slot and next_prime at slot.
	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:4319/api/pool", nil)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/pool: %d %s", rec.Code, rec.Body.String())
	}
	var view PoolView
	if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	if len(view.Groups) < 2 || view.Groups[0].Waiting != 1 || view.Groups[0].NextPrime == nil || view.Groups[0].NextPrime.Account != "b" || !view.Groups[0].NextPrime.At.Equal(slot) {
		t.Fatalf("before slot groups = %+v", view.Groups)
	}
	if view.Accounts[1].Groups[0].State != "waiting" || !view.Accounts[1].Groups[0].SlotHoldUntil.Equal(slot) {
		t.Fatalf("before slot account b = %+v", view.Accounts[1].Groups[0])
	}

	// Advance clock to slot and run the background primer loop.
	mu.Lock()
	now = slot
	mu.Unlock()

	ctx, cancel := context.WithCancel(context.Background())
	srv.primer.start(ctx)
	waitFor := func(desc string, cond func(agypool.State) bool) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if _, st, err := store.Load(); err == nil && cond(st) {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		cancel()
		srv.primer.stop()
		t.Fatalf("timed out waiting for %s", desc)
	}

	// Initial pass: Gemini succeeds, Opus fails attempt 1.
	waitFor("initial priming pass", func(st agypool.State) bool {
		gp := st.Accounts["b"].Groups[gemini.QuotaGroupGemini].Prime
		op := st.Accounts["b"].Groups[gemini.QuotaGroupNonGoogle].Prime
		return gp != nil && !gp.PrimedAt.IsZero() && op != nil && op.Failures == 1
	})

	// /api/pool shows retry 1 of 3 scheduled at slot+1m.
	recRetry := httptest.NewRecorder()
	srv.ServeHTTP(recRetry, httptest.NewRequest(http.MethodGet, "http://127.0.0.1:4319/api/pool", nil))
	var viewRetry PoolView
	if err := json.Unmarshal(recRetry.Body.Bytes(), &viewRetry); err != nil {
		t.Fatal(err)
	}
	if p := viewRetry.Accounts[1].Groups[1].Priming; p == nil || p.State != "retrying" || p.NextRetry != 1 || p.MaxRetries != 3 || !p.NextRetryAt.Equal(slot.Add(time.Minute)) {
		t.Fatalf("retrying priming view = %+v", p)
	}

	// Walk retries 1 (+1m), 2 (+10m), and 3 (+1h) until exhausted (4 failures).
	for i, step := range []time.Duration{time.Minute, 11 * time.Minute, 71 * time.Minute} {
		wantFailures := i + 2
		mu.Lock()
		now = slot.Add(step)
		mu.Unlock()
		waitFor(fmt.Sprintf("opus failure %d", wantFailures), func(st agypool.State) bool {
			op := st.Accounts["b"].Groups[gemini.QuotaGroupNonGoogle].Prime
			return op != nil && op.Failures == wantFailures
		})
	}
	cancel()
	srv.primer.stop()

	mu.Lock()
	gotCalls := append([]string(nil), calls...)
	gotLogged := append([]string(nil), logged...)
	mu.Unlock()
	if len(gotCalls) != 5 {
		t.Fatalf("expected 5 prime calls (1 gemini + 4 opus), got %v", gotCalls)
	}
	if len(gotLogged) < 4 {
		t.Fatalf("expected priming errors logged to serve journal, got %v", gotLogged)
	}

	// /api/pool now shows Opus priming exhausted failure on account b.
	rec2 := httptest.NewRecorder()
	srv.ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, "http://127.0.0.1:4319/api/pool", nil))
	var view2 PoolView
	if err := json.Unmarshal(rec2.Body.Bytes(), &view2); err != nil {
		t.Fatal(err)
	}
	bOpus := view2.Accounts[1].Groups[1]
	if bOpus.Priming == nil || bOpus.Priming.State != "failed" || bOpus.Priming.Attempts != 4 || bOpus.Priming.Error != "opus prime boom" {
		t.Fatalf("expected opus priming failure in /api/pool, got %+v (priming=%+v)", bOpus, bOpus.Priming)
	}
}
