package claudepool

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/nklisch/peeragent/internal/accountpool"
)

func (f rehearsal) gateway(t *testing.T, handler http.HandlerFunc) *gateway {
	t.Helper()
	up := httptest.NewServer(handler)
	t.Cleanup(up.Close)
	g := newGateway(f.Store, f.source)
	g.upstream = up.URL
	g.saveEvery = 0
	t.Cleanup(g.client.CloseIdleConnections)
	return g
}

func request(t *testing.T, url, model, local, agent string) *http.Response {
	t.Helper()
	body := `{"model":"claude-` + model + `-5","messages":[{"role":"user","content":"test"}],"metadata":{"user_id":"{\"account_uuid\":\"client\",\"session_id\":\"same-session\"}"},"tool":{"id":9876543210123456789},"stream":true}`
	req, err := http.NewRequestWithContext(t.Context(), "POST", url+"/v1/messages?beta=true", strings.NewReader(body))
	must(t, err)
	req.Header.Set("Authorization", "Bearer "+local)
	req.Header.Set("X-Api-Key", "must-stay-local")
	req.Header.Set("Cookie", "must-stay-local")
	req.Header.Set("Anthropic-Version", "test")
	req.Header.Set("X-Claude-Code-Session-Id", "same-session")
	req.Header.Set("X-Claude-Code-Agent-Id", agent)
	resp, err := http.DefaultClient.Do(req)
	must(t, err)
	return resp
}

func turn(t *testing.T, url, model, local, agent string, want int) string {
	t.Helper()
	resp := request(t, url, model, local, agent)
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	must(t, err)
	if resp.StatusCode != want || strings.Contains(string(data), "must-stay-local") || resp.Header.Get("Set-Cookie") != "" {
		t.Fatalf("unsafe response or status %d, want %d", resp.StatusCode, want)
	}
	return string(data)
}

func TestCutoverRehearsal(t *testing.T) {
	f := scratch(t, "blue", "green", "mint")
	f.ready(t)
	release := make(chan struct{})
	calls := make(chan string, 10)
	var count atomic.Int32
	g := f.gateway(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RequestURI() != "/v1/messages?beta=true" || r.Header.Get("Cookie") != "" || r.Header.Get("X-Api-Key") != "" || r.Header.Get("X-Claude-Code-Session-Id") != "same-session" || r.Header.Get("Anthropic-Version") != "test" {
			t.Error("wrong upstream request")
		}
		id := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer test-")
		raw, _ := io.ReadAll(r.Body)
		var msg message
		if json.Unmarshal(raw, &msg) != nil || !strings.Contains(string(msg.Metadata.User), "uuid-"+id) || !strings.Contains(string(msg.Metadata.User), "same-session") || !strings.Contains(string(raw), "9876543210123456789") {
			t.Error("lost message identity or tool input")
		}
		calls <- id
		first := count.Add(1) == 1
		if first {
			w.Header().Set(unified+"5h-utilization", "0.8")
		}
		w.Header().Set("Set-Cookie", "must-stay-local")
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "event: message_start\ndata: {}\n\n")
		w.(http.Flusher).Flush()
		if first {
			select {
			case <-release:
			case <-r.Context().Done():
				return
			case <-time.After(10 * time.Second):
				t.Error("start was buffered")
			}
		}
		fmt.Fprint(w, "event: message_stop\ndata: {}\n\n")
	})
	ln, err := net.Listen("tcp4", loopback)
	must(t, err)
	url := "http://" + ln.Addr().String()
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	done := make(chan error, 1)
	go func() { done <- g.run(ctx, ln) }()
	resp := request(t, url, "opus", "local-test", "")
	reader := bufio.NewReader(resp.Body)
	line, err := reader.ReadString('\n')
	must(t, err)
	close(release)
	if line != "event: message_start\n" || resp.Header.Get("Set-Cookie") != "" {
		t.Fatal("stream not forwarded correctly")
	}
	raw, err := io.ReadAll(reader)
	resp.Body.Close()
	must(t, err)
	if !strings.Contains(string(raw), "message_stop") || !f.view(t).Gateway {
		t.Fatal("incomplete session")
	}
	turn(t, url, "opus", "local-test", "", 200)
	turn(t, url, "fable", "local-test", "", 200)
	must(t, f.TakeOver("mint", "fable"))
	turn(t, url, "fable", "local-test", "", 200)
	turn(t, url, "sonnet", "local-test", "", 200)
	v := f.view(t)
	if v.Routes["opus"] != "green" || v.Routes["fable"] != "mint" || v.Routes["sonnet"] != "green" {
		t.Fatal("model routes disagree with listener")
	}
	turn(t, url, "opus", "strict", "", 200)
	turn(t, url, "opus", "other", "", 403)
	turn(t, url, "opus", "expired", "", 401)
	turn(t, url, "opus", "wrong", "", 401)
	for _, want := range []string{"p0", "p1", "p1", "p2", "p1", "p0"} {
		select {
		case got := <-calls:
			if got != want {
				t.Fatal("wrong subscription")
			}
		default:
			t.Fatal("missing turn")
		}
	}
	if len(calls) != 0 {
		t.Fatal("extra requests")
	}
	stop()
	must(t, <-done)
	f.move(t, true)
	if v := f.view(t); v.Gateway || len(v.Accounts) != 0 {
		t.Fatal("gateway still serving after rollback")
	}
}

// Install only synthetic native folders here. The cutover rehearsal covers
// the disk move and native usage command together.
func active(t *testing.T) rehearsal {
	t.Helper()
	f := scratch(t, "blue", "green")
	now := time.Now().UTC()
	for i, n := range []string{"blue", "green"} {
		dir := f.ManagedAccountDir(n)
		must(t, os.MkdirAll(dir, 0700))
		id := "p" + strconv.Itoa(i)
		c := savedLogin{"test-" + id, "refresh-" + id, now.Add(time.Hour).UnixMilli()}
		must(t, writeRecord(filepath.Join(dir, credentials), c.native("max")))
	}
	must(t, f.Update(now, func(c *accountpool.Config, st *accountpool.State) ([]accountpool.Event, error) {
		for i, n := range []string{"blue", "green"} {
			id := "p" + strconv.Itoa(i)
			c.Accounts = append(c.Accounts, accountpool.Account{Name: n, Priority: i, Enabled: true, Automatic: true, Claude: &accountpool.ClaudeOptions{Source: digest(id)}})
			recordWindows(st, n, []accountpool.Window{{ID: "weekly", Window: "weekly", Fraction: .8}, {ID: "fable", Window: "fable", Fraction: .6}}, accountpool.QuotaFromProbe, now)
		}
		return nil, nil
	}))
	return f
}

func TestGatewayAfterEmptyRoutingFile(t *testing.T) {
	f := active(t)
	// Both subscriptions have spent 20% of the week. Only green can serve.
	must(t, f.Limit("blue", "weekly", 10))
	path := f.Path("state.json")
	must(t, os.Truncate(path, 0))
	server := httptest.NewServer(f.gateway(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-p1" {
			t.Error("lost the weekly limit across restart")
		}
		fmt.Fprint(w, "{}")
	}))
	defer server.Close()
	turn(t, server.URL, "opus", "local-test", "", http.StatusOK)
	data, err := os.ReadFile(path)
	must(t, err)
	if !json.Valid(data) || f.view(t).Served["opus"] != "green" {
		t.Fatal("the completed turn did not rebuild routing state")
	}

	// A partial record might contain holds. Leave it for diagnosis.
	must(t, os.WriteFile(path, []byte("{"), 0600))
	turn(t, server.URL, "opus", "local-test", "", http.StatusServiceUnavailable)
	must(t, os.WriteFile(path, []byte("{}"), 0600))
	must(t, os.Truncate(f.Path("pool.json"), 0))
	if _, _, err := f.Load(); err == nil {
		t.Fatal("accepted an empty account configuration")
	}
}

func TestProviderAndRetry(t *testing.T) {
	for _, tc := range []struct {
		name  string
		code  int
		retry string
		want  []string
		state string
	}{
		{"overloaded", 529, "", []string{"p0", "p0", "p0"}, "ready"},
		{"rate", 429, "", []string{"p0", "p0", "p0", "p1"}, "cooling"},
		{"long", 503, "901", []string{"p0"}, "ready"},
		{"permission", 403, "", []string{"p0", "p1"}, "cooling"},
		{"invalid", 401, "", []string{"p0", "p1"}, "needs_sign_in"},
		{"week", 429, "3600", []string{"p0", "p1"}, "waiting"},
		{"request", 400, "", []string{"p0"}, "ready"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := active(t)
			calls := make(chan string, 10)
			g := f.gateway(t, func(w http.ResponseWriter, r *http.Request) {
				id := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer test-")
				calls <- id
				if id == "p0" {
					w.Header().Set("Retry-After", tc.retry)
					if tc.name == "week" {
						w.Header().Set(unified+"5h-status", "allowed")
						w.Header().Set(unified+"7d-status", "rejected")
						w.Header().Set(unified+"7d-reset", strconv.FormatInt(time.Now().Add(3*time.Hour).Unix(), 10))
					}
					http.Error(w, "must-stay-local", tc.code)
					return
				}
				fmt.Fprint(w, "{}")
			})
			waits := make(chan time.Duration, 4)
			g.wait = func(_ context.Context, d time.Duration) bool { waits <- d; return true }
			s := httptest.NewServer(g)
			defer s.Close()
			want := 200
			if tc.code == 400 || tc.code >= 500 {
				want = tc.code
			}
			turn(t, s.URL, "opus", "local-test", "", want)
			var got []string
			for len(calls) > 0 {
				got = append(got, <-calls)
			}
			if !slices.Equal(got, tc.want) {
				t.Fatal("wrong retry or failover sequence")
			}
			if len(tc.want) > 2 && (len(waits) != 2 || <-waits != 2*time.Second || <-waits != 4*time.Second) {
				t.Fatal("wrong retry delay")
			}
			v := f.view(t)
			if v.Accounts[0].Groups[0].State != tc.state {
				t.Fatal("wrong state", v.Accounts[0].Groups[0].State)
			}
			if tc.name == "week" && time.Until(v.Accounts[0].Holds[general]) < 2*time.Hour {
				t.Fatal("ignored weekly hold")
			}
			if tc.code >= 500 && !v.Accounts[0].CooldownUntil.IsZero() {
				t.Fatal("paused an account for the provider's failure")
			}
			if tc.code == 400 {
				_, st, err := f.Load()
				must(t, err)
				if len(st.Active) != 0 {
					t.Fatal("committed failed turn")
				}
			}
		})
	}
}

func TestFableOnlyHoldAndExhaustion(t *testing.T) {
	f := active(t)
	g := f.gateway(t, func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if strings.Contains(string(raw), "fable") {
			w.Header().Set(unified+"7d-fable-status", "rejected")
			delay := 1800
			if strings.HasSuffix(r.Header.Get("Authorization"), "p0") {
				delay = 1200
			}
			w.Header().Set("Retry-After", strconv.Itoa(delay))
			w.WriteHeader(429)
			return
		}
		if !strings.HasSuffix(r.Header.Get("Authorization"), "p0") {
			t.Error("Fable moved general work")
		}
		fmt.Fprint(w, "{}")
	})
	s := httptest.NewServer(g)
	defer s.Close()
	resp := request(t, s.URL, "fable", "local-test", "")
	resp.Body.Close()
	delay, _ := strconv.Atoi(resp.Header.Get("Retry-After"))
	if resp.StatusCode != 429 || delay < 1150 || delay > 1200 {
		t.Fatal("wrong recovery time", delay)
	}
	turn(t, s.URL, "opus", "local-test", "", 200)
	v := f.view(t)
	if v.FirstBack["fable"].Sub(time.Now()) < 19*time.Minute || v.FirstBack["opus"].IsZero() || v.FirstBack["opus"].After(time.Now()) {
		t.Fatal("family-specific pool returns disagree with gateway retry")
	}
	if v.Routes["fable"] != "" {
		t.Fatal("held Fable still available")
	}
}

func TestNoStreamReplay(t *testing.T) {
	f := active(t)
	var calls atomic.Int32
	g := f.gateway(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "event: content_block_delta\ndata: {}\n\n")
	})
	s := httptest.NewServer(g)
	defer s.Close()
	resp := request(t, s.URL, "opus", "local-test", "")
	defer resp.Body.Close()
	if _, err := io.ReadAll(resp.Body); err == nil {
		t.Fatal("silently accepted a truncated stream")
	}
	_, st, err := f.Load()
	must(t, err)
	if len(st.Active) != 0 || calls.Load() != 1 {
		t.Fatal("partial reply replayed or promoted")
	}
}

func TestRefreshAndForcedBranch(t *testing.T) {
	f := active(t)
	must(t, f.Update(time.Now(), func(c *accountpool.Config, _ *accountpool.State) ([]accountpool.Event, error) {
		c.Accounts[1].Claude.Subagents = true
		return nil, nil
	}))
	f.cli(t, `echo '{"claudeAiOauth":{"accessToken":"renewed","refreshToken":"rotated","expiresAt":4102444800000}}' >.credentials.json`)
	var calls atomic.Int32
	g := f.gateway(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		switch r.Header.Get("Authorization") {
		case "Bearer test-p0":
			w.WriteHeader(401)
		case "Bearer renewed":
			fmt.Fprint(w, "main")
		case "Bearer test-p1":
			fmt.Fprint(w, "agent")
		default:
			t.Error("unexpected login")
		}
	})
	s := httptest.NewServer(g)
	defer s.Close()
	if turn(t, s.URL, "opus", "strict", "", 200) != "main" || turn(t, s.URL, "opus", "strict", "child", 200) != "agent" || calls.Load() != 3 {
		t.Fatal("wrong branch or refresh")
	}
	_, st, err := f.Load()
	must(t, err)
	if len(st.Active) > 0 {
		t.Fatal("explicit pins changed automatic routes")
	}
}

func TestDistributionAndExpiredLogin(t *testing.T) {
	f := active(t)
	c := savedLogin{"expired", "refresh-p0", 1}
	must(t, writeRecord(filepath.Join(f.ManagedAccountDir("blue"), credentials), c.native("max")))
	f.cli(t, `echo '{"claudeAiOauth":{"accessToken":"renewed","refreshToken":"rotated","expiresAt":4102444800000}}' >.credentials.json`)
	g := f.gateway(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("Authorization") {
		case "Bearer renewed":
			fmt.Fprint(w, "first")
		case "Bearer test-p1":
			fmt.Fprint(w, "second")
		default:
			t.Error("reused expired login")
		}
	})
	s := httptest.NewServer(g)
	defer s.Close()
	for _, tc := range []struct{ agent, want string }{{"", "first"}, {"child", "second"}, {"", "first"}, {"child", "second"}} {
		if turn(t, s.URL, "opus", "spread", tc.agent, 200) != tc.want {
			t.Fatal("distributed assignment changed")
		}
	}
	if f.view(t).Served["opus"] != "green" {
		t.Fatal("last served account missing")
	}
}

func TestClientDisconnectCancelsUpstream(t *testing.T) {
	f := active(t)
	stopped := make(chan struct{})
	g := f.gateway(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "event: message_start\ndata: {}\n\n")
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
			close(stopped)
		case <-time.After(15 * time.Second):
			t.Error("no cancellation")
		}
	})
	s := httptest.NewServer(g)
	defer s.Close()
	resp := request(t, s.URL, "opus", "local-test", "")
	resp.Body.Close()
	select {
	case <-stopped:
	case <-time.After(20 * time.Second):
		t.Fatal("upstream still open")
	}
}

func TestProviderDeadlinesAndPartialUpdates(t *testing.T) {
	f := active(t)
	now := time.Now().UTC().Truncate(time.Second)
	var h = http.Header{}
	h.Set(unified+"5h-status", "rejected")
	h.Set(unified+"5h-reset", strconv.FormatInt(now.Add(time.Hour).Unix(), 10))
	h.Set(unified+"7d-status", "rejected")
	h.Set(unified+"7d-reset", now.Add(2*time.Hour).Format(time.RFC3339))
	h.Set("Retry-After", now.Add(5*time.Minute).Format(http.TimeFormat))
	o := observe(429, h, now, "fable")
	if o.after != 5*time.Minute || !o.holds[general].Equal(now.Add(2*time.Hour)) {
		t.Fatal("wrong reset")
	}
	g := newGateway(f.Store, f.source)
	g.saveEvery = 0
	must(t, g.record("blue", o, now))
	must(t, g.record("blue", observation{status: 200, windows: []accountpool.Window{{ID: "5h", Window: "5h", Fraction: .8}}}, now.Add(time.Minute)))
	v := f.view(t)
	if len(v.Accounts[0].Groups[0].Quota.Windows) != 3 || v.Routes["opus"] != "green" {
		t.Fatal("lost model week or hold on successful response")
	}
	v, err := f.Snapshot(now.Add(2 * time.Hour))
	must(t, err)
	if len(v.Accounts[0].Holds) != 0 {
		t.Fatal("provider hold did not expire")
	}
}

func TestRecoveryBeforeOutput(t *testing.T) {
	f := active(t)
	var calls atomic.Int32
	g := f.gateway(t, func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.Header.Get("Authorization"), "p0") {
			t.Error("switched before retry")
		}
		if calls.Add(1) == 1 {
			w.WriteHeader(502)
			return
		}
		fmt.Fprint(w, "ok")
	})
	g.wait = func(context.Context, time.Duration) bool { return true }
	s := httptest.NewServer(g)
	defer s.Close()
	if turn(t, s.URL, "opus", "local-test", "", 200) != "ok" || calls.Load() != 2 {
		t.Fatal("missing same-account retry")
	}
}

func TestFableLimitKeepsOtherModels(t *testing.T) {
	f := active(t)
	g := f.gateway(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.Header.Get("Authorization"), "p0") {
			fmt.Fprint(w, "first")
		} else {
			fmt.Fprint(w, "second")
		}
	})
	s := httptest.NewServer(g)
	defer s.Close()
	if turn(t, s.URL, "fable", "local-test", "", 200) != "first" {
		t.Fatal("wrong initial route")
	}
	must(t, f.Limit("blue", "fable", 40))
	if turn(t, s.URL, "fable", "local-test", "", 200) != "second" || turn(t, s.URL, "opus", "local-test", "", 200) != "first" {
		t.Fatal("did not split at Fable threshold")
	}
	must(t, f.Limit("blue", "fable", 98))
	if turn(t, s.URL, "fable", "local-test", "", 200) != "second" {
		t.Fatal("lost lane after recovery")
	}
	must(t, f.TakeOver("blue", "fable"))
	if turn(t, s.URL, "fable", "local-test", "", 200) != "first" {
		t.Fatal("manual override ignored")
	}
}

func TestMissingLoginDuringProbe(t *testing.T) {
	f := active(t)
	must(t, os.Remove(filepath.Join(f.ManagedAccountDir("blue"), credentials)))
	if _, err := f.Probe(t.Context(), "blue"); err != signIn || f.view(t).Accounts[0].SignIn != "needs_sign_in" {
		t.Fatal("missing login did not block account")
	}
}

func TestFableUnspecifiedRejectionIsLocal(t *testing.T) {
	for _, mode := range []string{"bare", "aggregate", "long wait", "shared"} {
		t.Run(mode, func(t *testing.T) {
			f := active(t)
			g := f.gateway(t, func(w http.ResponseWriter, r *http.Request) {
				switch mode {
				case "aggregate":
					w.Header().Set(unified+"status", "rejected")
				case "long wait":
					w.Header().Set("Retry-After", "1800")
				case "shared":
					w.Header().Set(unified+"7d-status", "rejected")
				}
				w.WriteHeader(429)
			})
			g.wait = func(context.Context, time.Duration) bool { return true }
			s := httptest.NewServer(g)
			defer s.Close()
			resp := request(t, s.URL, "fable", "local-test", "")
			raw, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			must(t, err)
			group := "fable"
			if mode == "shared" {
				group = general
			}
			if resp.StatusCode != 429 || !strings.Contains(string(raw), "pool usage limit ("+group+")") {
				t.Fatal(resp.StatusCode, string(raw))
			}
			v := f.view(t)
			for _, a := range v.Accounts {
				if !a.CooldownUntil.IsZero() || a.Holds[group].IsZero() || a.available("opus", false) != (mode != "shared") {
					t.Fatal(a)
				}
			}
		})
	}
}

func TestFullFableWeekOnPin(t *testing.T) {
	f := active(t)
	now := time.Now().UTC()
	must(t, f.Update(now, func(_ *accountpool.Config, st *accountpool.State) ([]accountpool.Event, error) {
		recordWindows(st, "blue", []accountpool.Window{{Window: "fable", ResetAt: now.Add(time.Hour)}}, accountpool.QuotaFromProbe, now)
		return nil, nil
	}))
	g := f.gateway(t, func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if strings.Contains(string(raw), "fable") {
			t.Error("sent pinned Fable to a full account")
		}
		fmt.Fprint(w, "ok")
	})
	s := httptest.NewServer(g)
	defer s.Close()
	resp := request(t, s.URL, "fable", "strict", "")
	raw, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	must(t, err)
	delay, _ := strconv.Atoi(resp.Header.Get("Retry-After"))
	if resp.StatusCode != 429 || !strings.Contains(string(raw), "account usage limit (fable)") || delay < 3550 || delay > 3600 {
		t.Fatal(resp.StatusCode, string(raw), resp.Header)
	}
	turn(t, s.URL, "haiku", "strict", "", 200)
}

// Hold complete synthetic turns upstream together, so the test counts usable
// slots independently of network speed or the machine's load.
func TestGatewayParallelTurns(t *testing.T) {
	f := active(t)
	must(t, f.SetSplit(accountpool.ClaudeSplit{Enabled: true, Across: 2, Top: 2}))
	started := make(chan struct{}, 40)
	release := make(chan struct{})
	g := f.gateway(t, func(w http.ResponseWriter, r *http.Request) {
		started <- struct{}{}
		<-release
		accountReply(w, r)
	})
	done := make(chan string, 40)
	for i := range 40 {
		go func() { done <- splitTurn(g, fmt.Sprintf("parallel-%d", i), "opus", "", "local-test") }()
	}
	for range 40 {
		select {
		case <-started:
		case got := <-done:
			close(release)
			t.Fatalf("request failed before reaching upstream: %s", got)
		}
	}
	counts := g.counts()
	close(release)
	if counts.Active != 40 || counts.Waiting != 0 {
		t.Fatal(counts)
	}
	load := map[string]int{}
	for range 40 {
		load[<-done]++
	}
	if load["p0"] != 20 || load["p1"] != 20 || g.counts().Completed != 40 {
		t.Fatalf("unexpected distribution %v, counters %+v", load, g.counts())
	}
}

func TestPerSessionLimit(t *testing.T) {
	f := active(t)
	started := make(chan string, 41)
	release := make(chan struct{})
	g := f.gateway(t, func(w http.ResponseWriter, r *http.Request) {
		started <- r.Header.Get("X-Claude-Code-Session-Id")
		<-release
		accountReply(w, r)
	})
	done := make(chan string, 41)
	for i := range 40 {
		go func() { done <- splitTurn(g, "busy", "opus", fmt.Sprint(i), "local-test") }()
	}
	for range 40 {
		select {
		case <-started:
		case got := <-done:
			close(release)
			t.Fatalf("request failed before reaching upstream: %s", got)
		}
	}
	go func() { done <- splitTurn(g, "other", "opus", "", "local-test") }()
	if id := <-started; id != "other" {
		t.Error("expected independent session")
	}
	counts := g.counts()
	close(release)
	if counts.Sessions != 2 || counts.Active != 41 || counts.Waiting != 0 {
		t.Fatal(counts)
	}
	for range 41 {
		if got := <-done; got != "p0" {
			t.Fatal(got)
		}
	}
	if counts := g.counts(); counts.Sessions != 0 || counts.Waiting != 0 || counts.Active != 0 {
		t.Fatal(counts)
	}
}

func TestSessionQueue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := &gateway{}
		for range 40 {
			release, _ := g.slots.acquire(t.Context(), "busy", requestsPerSession)
			defer release()
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go func() {
			if slot, _ := g.slots.acquire(ctx, "busy", requestsPerSession); slot != nil {
				slot()
				t.Error("41st request got a slot in a full session")
			}
		}()
		synctest.Wait()
		if counts := g.counts(); counts.Active != 40 || counts.Waiting != 1 {
			t.Fatal(counts)
		}
		cancel()
		synctest.Wait()
		if counts := g.counts(); counts.Active != 40 || counts.Waiting != 0 {
			t.Fatal(counts)
		}
	})
}

// Claude Code repeats the account in metadata. Only that field may change,
// even if a tool argument contains exactly the same serialized identity.
func TestGatewayIdentityRewrite(t *testing.T) {
	const identity = `"{\"account_uuid\":\"original\",\"session_id\":\"same\"}"`
	for _, tool := range []string{`{ "id": 9876543210123456789 }`, identity} {
		raw := []byte(`{"model":"claude-opus","tool":` + tool + `,"meta\u0064ata":{"user_id":` + identity + `}}`)
		m := message{raw: raw}
		must(t, json.Unmarshal(raw, &m))
		if key := m.route(httptest.NewRequest("POST", "/v1/messages", nil)); key.session != "same" {
			t.Fatal("lost metadata-only session")
		}
		for _, to := range []string{"first", "second", "original"} {
			out, err := m.body(to)
			must(t, err)
			if to == "original" && &out[0] != &raw[0] {
				t.Fatal("copied unchanged prompt")
			}
			var decoded struct {
				Tool     json.RawMessage
				Metadata struct {
					User string `json:"user_id"`
				}
			}
			must(t, json.Unmarshal(out, &decoded))
			if string(decoded.Tool) != tool || decoded.Metadata.User != `{"account_uuid":"`+to+`","session_id":"same"}` {
				t.Fatal("rewrote information outside account identity")
			}
		}
	}
}

func TestPerAccountLimit(t *testing.T) {
	f := active(t)
	started := make(chan struct{}, 81)
	release := make(chan struct{})
	g := f.gateway(t, func(w http.ResponseWriter, r *http.Request) {
		started <- struct{}{}
		<-release
		accountReply(w, r)
	})
	defer close(release)
	done := make(chan string, 81)
	for i := range 80 {
		go func() { done <- splitTurn(g, fmt.Sprint(i/40), "opus", fmt.Sprint(i), "local-test") }()
	}
	for range 80 {
		select {
		case <-started:
		case got := <-done:
			t.Fatal("request failed before upstream", got)
		}
	}
	go func() { done <- splitTurn(g, "third", "sonnet", "", "local-test") }()
	for g.counts().Waiting == 0 {
		select {
		case <-started:
			t.Fatal("81st request reached busy account")
		case got := <-done:
			t.Fatal("queued request failed", got)
		case <-time.After(10 * time.Millisecond):
		}
	}
	if c := g.counts(); c.Active != 80 || c.Sessions != 3 || c.Waiting != 1 || c.PerAccount != 80 {
		t.Fatal(c)
	}
	// Changing eligibility while queued must affect the next upstream request.
	_, err := f.SetEnabled("blue", false)
	must(t, err)
	release <- struct{}{}
	if got := <-done; got != "p0" {
		t.Fatal(got)
	}
	<-started
	for range 80 {
		release <- struct{}{}
	}
	green := 0
	for range 80 {
		switch got := <-done; got {
		case "p1":
			green++
		case "p0":
		default:
			t.Fatal(got)
		}
	}
	if c := g.counts(); green != 1 || c.Active != 0 || c.Waiting != 0 {
		t.Fatal(green, c)
	}
}
