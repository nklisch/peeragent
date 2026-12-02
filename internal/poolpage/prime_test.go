package poolpage

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/nklisch/peeragent/internal/agypool"
	"github.com/nklisch/peeragent/internal/gemini"
)

// The server's background primer runs due priming jobs without any browser
// polling, and /api/pool exposes slots, waiting state, next priming, and
// failed priming jobs.
func TestServerPrimerAndPoolViewShowStagger(t *testing.T) {
	if !agypool.QuotaReadable() {
		t.Skip("quota is read on Linux only")
	}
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
	failOpus := true

	srv, err := New(Options{
		Store: store,
		Now: func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return now
		},
		PrimeInterval: 10 * time.Millisecond,
		Prime: func(_ context.Context, account, group string) error {
			mu.Lock()
			calls = append(calls, account+":"+group)
			fail := group == gemini.QuotaGroupNonGoogle && failOpus
			mu.Unlock()
			if fail {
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
	// Wait for initial pass to commit (Gemini primed, Opus attempt 1 failed).
	waitFor("initial priming pass", func(st agypool.State) bool {
		gp := st.Accounts["b"].Groups[gemini.QuotaGroupGemini].Prime
		op := st.Accounts["b"].Groups[gemini.QuotaGroupNonGoogle].Prime
		return gp != nil && !gp.PrimedAt.IsZero() && op != nil && op.Failures == 1
	})
	// Advance past retry delay for Opus's single retry (fails -> exhausted).
	mu.Lock()
	now = slot.Add(2 * time.Minute)
	mu.Unlock()
	waitFor("opus retry failure", func(st agypool.State) bool {
		op := st.Accounts["b"].Groups[gemini.QuotaGroupNonGoogle].Prime
		return op != nil && op.Failures == 2
	})
	cancel()
	srv.primer.stop()

	mu.Lock()
	gotCalls := append([]string(nil), calls...)
	mu.Unlock()
	if len(gotCalls) != 3 {
		t.Fatalf("expected 3 prime calls (1 gemini + 2 opus), got %v", gotCalls)
	}

	// /api/pool now shows Opus priming failure on account b.
	rec2 := httptest.NewRecorder()
	srv.ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, "http://127.0.0.1:4319/api/pool", nil))
	var view2 PoolView
	if err := json.Unmarshal(rec2.Body.Bytes(), &view2); err != nil {
		t.Fatal(err)
	}
	bOpus := view2.Accounts[1].Groups[1]
	if bOpus.Priming == nil || bOpus.Priming.State != "failed" || bOpus.Priming.Error != "opus prime boom" {
		t.Fatalf("expected opus priming failure in /api/pool, got %+v (priming=%+v)", bOpus, bOpus.Priming)
	}
}
