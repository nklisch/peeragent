package claudepool

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nklisch/peeragent/internal/accountpool"
)

// An overload met by many requests at once pauses nothing: the next request
// is served as soon as the provider is well.
func TestAnOverloadPausesNoAccount(t *testing.T) {
	f := active(t)
	var well atomic.Bool
	g := f.gateway(t, func(w http.ResponseWriter, r *http.Request) {
		if !well.Load() {
			w.Header().Set("Retry-After", "7")
			w.WriteHeader(529)
			return
		}
		fmt.Fprint(w, "{}")
	})
	g.wait = func(context.Context, time.Duration) bool { return true }
	s := httptest.NewServer(g)
	defer s.Close()
	var wg sync.WaitGroup
	for range 12 {
		wg.Go(func() {
			resp := request(t, s.URL, "opus", "local-test", "")
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != 529 || resp.Header.Get("Retry-After") == "" || !strings.Contains(string(body), "overloaded_error") || !strings.Contains(string(body), "not a usage limit") {
				t.Errorf("status %d %s", resp.StatusCode, body)
			}
		})
	}
	wg.Wait()
	for _, a := range f.view(t).Accounts {
		if !a.CooldownUntil.IsZero() || a.Groups[0].State != "ready" {
			t.Fatalf("%s is %s until %v", a.Name, a.Groups[0].State, a.CooldownUntil)
		}
	}
	well.Store(true)
	turn(t, s.URL, "opus", "local-test", "", 200)
}

// Rate limits met together are one failure, not a streak of them.
func TestLimitsMetTogetherPauseOnce(t *testing.T) {
	f := active(t)
	g := newGateway(f.Store, f.source)
	g.saveEvery = 0
	now := time.Now().UTC()
	for range 12 {
		must(t, g.record("blue", observation{status: 429}, now))
	}
	if wait := f.view(t).Accounts[0].CooldownUntil.Sub(now); wait != 30*time.Second {
		t.Fatalf("paused %v", wait)
	}
	must(t, g.record("blue", observation{status: 429}, now.Add(time.Minute)))
	_, st, err := f.Load()
	must(t, err)
	if wait := st.Account("blue").CooldownUntil.Sub(now.Add(time.Minute)); wait != time.Minute {
		t.Fatalf("second pause %v", wait)
	}
}

func TestTheProvidersWordsAboutARequestGoThrough(t *testing.T) {
	f := active(t)
	status, body := 0, ""
	g := f.gateway(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Set-Cookie", "must-stay-local")
		w.WriteHeader(status)
		fmt.Fprint(w, body)
	})
	s := httptest.NewServer(g)
	defer s.Close()
	for _, status = range []int{400, 404, 413, 422} {
		body = `{"type":"error","error":{"type":"invalid_request_error","message":"prompt is too long: 210000 tokens > 200000 maximum"}}`
		if got := turn(t, s.URL, "opus", "local-test", "", status); got != body {
			t.Fatalf("%d answered %s", status, got)
		}
	}
	status, body = 400, "<html>must-stay-local</html>"
	if got := turn(t, s.URL, "opus", "local-test", "", 400); !strings.Contains(got, "Claude gateway") {
		t.Fatalf("passed on %s", got)
	}
}

func TestAMarkedAccountIsTriedAgain(t *testing.T) {
	f := active(t)
	f.cli(t, `echo '{"type":"control_response","response":{"request_id":"meter","subtype":"success","response":{"rate_limits_available":true,"rate_limits":{"five_hour":{"utilization":10},"seven_day":{"utilization":20}}}}}'`)
	mark := func(ago time.Duration) {
		must(t, f.Update(time.Now(), func(_ *accountpool.Config, st *accountpool.State) ([]accountpool.Event, error) {
			a := st.Account("blue")
			a.NeedsSignIn, a.QuotaProbedAt = time.Now().UTC().Add(-ago), time.Now().UTC().Add(-ago)
			st.Accounts["blue"] = a
			return nil, nil
		}))
	}
	for _, tc := range []struct {
		ago  time.Duration
		want string
	}{{time.Minute, "needs_sign_in"}, {11 * time.Minute, "signed_in"}} {
		mark(tc.ago)
		_, err := f.Probe(t.Context(), "blue")
		must(t, err)
		if got := f.view(t).Accounts[0].SignIn; got != tc.want {
			t.Fatalf("marked %v ago: %s", tc.ago, got)
		}
	}
}
