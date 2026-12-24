package claudepool

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nklisch/peeragent/internal/accountpool"
	"github.com/nklisch/peeragent/internal/jobs"
)

func splitTurn(g *gateway, session, family, agent, grant string) string {
	req := httptest.NewRequest("POST", "/v1/messages", strings.NewReader(`{"model":"claude-`+family+`"}`))
	req.Header.Set("Authorization", "Bearer "+grant)
	req.Header.Set("X-Claude-Code-Session-Id", session)
	req.Header.Set("X-Claude-Code-Agent-Id", agent)
	rec := httptest.NewRecorder()
	g.ServeHTTP(rec, req)
	if rec.Code != 200 {
		return fmt.Sprintf("%d: %s", rec.Code, rec.Body.String())
	}
	return rec.Body.String()
}

func accountReply(w http.ResponseWriter, r *http.Request) {
	fmt.Fprint(w, strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer test-"))
}

func TestSplitRoutes(t *testing.T) {
	f := scratch(t, "one", "two", "three", "four")
	f.ready(t)
	_, err := f.SetPriority("three", -1)
	must(t, err)
	must(t, f.SetSplit(accountpool.ClaudeSplit{Enabled: true, Across: 2, Top: 3}))
	g := f.gateway(t, accountReply)
	check := func(session, family, agent, grant, want string) {
		t.Helper()
		if got := splitTurn(g, session, family, agent, grant); got != want {
			t.Fatalf("%s %s got %q, want %q", session, family, got, want)
		}
	}
	check("a", "opus", "", "local-test", "p2")
	check("b", "opus", "", "local-test", "p0")
	check("c", "opus", "", "local-test", "p2")
	g = f.gateway(t, accountReply)
	check("a", "sonnet", "child", "local-test", "p2")
	check("a", "opus", "", "strict", "p0")
	must(t, f.TakeOver("four", "fable"))
	check("a", "fable", "", "local-test", "p3")
	check("a", "opus", "", "local-test", "p2")
	// The fake usage reply has no Opus window. A model hold still applies.
	now := time.Now().UTC()
	must(t, g.record("three", observation{status: 429, holds: map[string]time.Time{"opus": now.Add(time.Hour)}}, now))
	v := f.view(t)
	if !slices.Equal(v.Members["opus"], []string{"one", "two"}) || !slices.Equal(v.Members["sonnet"], []string{"three", "one"}) {
		t.Fatal(v.Members)
	}
	check("a", "opus", "", "local-test", "p1")
	must(t, f.Limit("one", "weekly", 20))
	check("b", "opus", "", "local-test", "p1")
	must(t, f.Limit("two", "weekly", 20))
	v = f.view(t)
	if v.Routes["opus"] != "" || !v.FirstBack["opus"].After(now) {
		t.Fatal("did not report exhaustion within priority range", v)
	}
	if got := splitTurn(g, "d", "opus", "", "local-test"); !strings.HasPrefix(got, "429:") {
		t.Fatal("escaped the selected range", got)
	}
	must(t, f.Limit("one", "weekly", 95))
	must(t, f.Limit("two", "weekly", 95))
	check("a", "opus", "", "local-test", "p1")
	check("d", "opus", "", "local-test", "p0")
}

func TestSplitCapacityAndConcurrentStarts(t *testing.T) {
	f := active(t)
	must(t, f.SetSplit(accountpool.ClaudeSplit{Enabled: true, Across: 2, Top: 2}))
	started, finish := make(chan struct{}), make(chan struct{})
	g := f.gateway(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Claude-Code-Session-Id") == "first" {
			close(started)
			<-finish
		}
		accountReply(w, r)
	})
	done := make(chan string, 1)
	go func() { done <- splitTurn(g, "first", "opus", "", "local-test") }()
	<-started
	second := splitTurn(g, "second", "opus", "", "local-test")
	close(finish)
	if first := <-done; first != "p0" || second != "p1" {
		t.Fatalf("concurrent sessions got %s and %s", first, second)
	}
	g = f.gateway(t, accountReply)
	must(t, f.Limit("blue", "weekly", 22))
	if got := splitTurn(g, "first", "opus", "", "local-test"); got != "p0" {
		t.Fatal("low room moved existing session", got)
	}
	if got := splitTurn(g, "third", "opus", "", "local-test"); got != "p1" {
		t.Fatal("did not weight new session by remaining room", got)
	}
}

func TestSplitManualRebalance(t *testing.T) {
	f := active(t)
	t.Setenv("CLAUDE_CONFIG_DIR", f.home)
	must(t, os.MkdirAll(filepath.Join(f.home, "sessions"), 0700))
	process := jobs.IdentifyProcess(os.Getpid())
	must(t, writeRecord(filepath.Join(f.home, "sessions", fmt.Sprint(process.PID)+".json"), map[string]any{
		"pid": process.PID, "procStart": process.StartTime, "sessionId": "open-before-deploy",
	}))
	must(t, f.SetSplit(accountpool.ClaudeSplit{Enabled: true, Across: 1, Top: 2}))
	g := f.gateway(t, accountReply)
	for _, id := range []string{"existing-one", "existing-two", "existing-three"} {
		if got := splitTurn(g, id, "opus", "", "local-test"); got != "p0" {
			t.Fatal(got)
		}
	}
	must(t, f.SetSplit(accountpool.ClaudeSplit{Enabled: true, Across: 2, Top: 2}))
	preview, err := f.Rebalance(false)
	must(t, err)
	if preview.Moved != 1 || preview.Assigned != 1 || preview.Kept != 2 || f.view(t).Recent["blue"] != 3 {
		t.Fatal("preview changed pins or got wrong distribution", preview)
	}
	// An older response finishing after the manual choice cannot undo it.
	must(t, f.SetSplit(accountpool.ClaudeSplit{Enabled: true, Across: 1, Top: 2}))
	started, finish := make(chan struct{}), make(chan struct{})
	stream := f.gateway(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-p0" {
			t.Error("in-flight response started on wrong account")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "event: message_start\n\n")
		w.(http.Flusher).Flush()
		close(started)
		<-finish
		fmt.Fprint(w, "event: message_stop\n\n")
	})
	done := make(chan string, 1)
	go func() { done <- splitTurn(stream, "open-before-deploy", "opus", "", "local-test") }()
	<-started
	must(t, f.SetSplit(accountpool.ClaudeSplit{Enabled: true, Across: 2, Top: 2}))
	plan, err := f.Rebalance(true)
	close(finish)
	if reply := <-done; !strings.Contains(reply, "message_stop") {
		t.Fatal(reply)
	}
	must(t, err)
	if plan.Counts["green"] != 2 || plan.Counts["blue"] != 2 {
		t.Fatal(plan)
	}
	g = f.gateway(t, accountReply)
	if got := splitTurn(g, "open-before-deploy", "opus", "", "local-test"); got != "p1" {
		t.Fatal("lost manual assignment", got)
	}
	again, err := f.Rebalance(true)
	must(t, err)
	if again.Moved != 0 || again.Kept != 4 {
		t.Fatal("repeated rebalance moved settled sessions", again)
	}
	data, err := os.ReadFile(f.Path("state.json"))
	must(t, err)
	if strings.Contains(string(data), "open-before-deploy") || strings.Contains(string(data), "existing-one") {
		t.Fatal("raw session ID persisted")
	}
}

func TestSplitLastKnownUsage(t *testing.T) {
	f := scratch(t, "first", "second", "third")
	f.ready(t)
	must(t, f.SetSplit(accountpool.ClaudeSplit{Enabled: true, Across: 2}))
	now := time.Now().UTC()
	later := now.Add(time.Hour)
	must(t, f.Update(now, func(_ *accountpool.Config, st *accountpool.State) ([]accountpool.Event, error) {
		recordWindows(st, "first", []accountpool.Window{
			{Window: "weekly", Fraction: .5, ResetAt: later.Add(time.Hour)},
			{Window: "opus", Fraction: .01, ResetAt: later.Add(time.Minute)},
		}, accountpool.QuotaFromProbe, now)
		recordWindows(st, "second", []accountpool.Window{{Window: "weekly"}}, accountpool.QuotaFromProbe, now)
		recordWindows(st, "third", []accountpool.Window{{Window: "weekly", Fraction: .8}}, accountpool.QuotaFromProbe, later)
		return nil, nil
	}))
	v, err := f.Snapshot(later)
	must(t, err)
	if !slices.Equal(v.Members["sonnet"], []string{"first", "third"}) || !slices.Equal(v.Members["opus"], []string{"third"}) {
		t.Fatal("old readings must keep both priority and limits", v.Members)
	}
	must(t, f.Update(later, func(_ *accountpool.Config, st *accountpool.State) ([]accountpool.Event, error) {
		recordWindows(st, "first", []accountpool.Window{{Window: "weekly", Fraction: .4}}, accountpool.QuotaFromJob, later)
		return nil, nil
	}))
	v, err = f.Snapshot(later)
	must(t, err)
	if !slices.Equal(v.Members["opus"], []string{"third"}) {
		t.Fatal("partial reading lost a model limit", v.Members)
	}
	v, err = f.Snapshot(later.Add(time.Minute))
	must(t, err)
	if !slices.Equal(v.Members["opus"], []string{"first", "third"}) {
		t.Fatal("model reset did not restore priority", v.Members)
	}
}

func TestSplitAllAvailable(t *testing.T) {
	f := scratch(t, "signedout", "waiting", "low", "canceled", "full", "another", "backup")
	f.ready(t)
	g := f.gateway(t, accountReply)
	t.Setenv("CLAUDE_CONFIG_DIR", f.home)
	now := time.Now().UTC()
	must(t, g.record("signedout", observation{status: 401}, now))
	must(t, g.record("waiting", observation{status: 429, holds: map[string]time.Time{general: now.Add(time.Hour)}}, now))
	must(t, f.MarkCanceled("canceled"))
	must(t, f.Limit("low", "weekly", 42))
	must(t, f.SetSplit(accountpool.ClaudeSplit{Enabled: true, Across: 3, Top: 3}))
	if got := splitTurn(g, "warm", "opus", "", "local-test"); got != "p2" {
		t.Fatal("expected sole eligible account in fixed range", got)
	}
	must(t, f.SetSplit(accountpool.ClaudeSplit{Enabled: true, Across: 3}))
	v := f.view(t)
	if !slices.Equal(v.Members["opus"], []string{"low", "full", "another"}) {
		t.Fatal(v.Members)
	}
	for _, order := range v.Orders {
		if order.Group != "opus" {
			continue
		}
		for _, p := range order.Entries[:4] {
			if p.State != "ready" {
				t.Fatalf("blocked account ahead of ready accounts: %v", order.Entries)
			}
		}
	}
	for _, tc := range []struct{ id, want string }{{"warm", "p2"}, {"first", "p4"}, {"second", "p5"}} {
		if got := splitTurn(g, tc.id, "opus", "", "local-test"); got != tc.want {
			t.Fatalf("session %s reached %s, want %s", tc.id, got, tc.want)
		}
	}
	preview, err := f.Rebalance(false)
	must(t, err)
	if preview.Moved != 0 || len(preview.Counts) != 3 {
		t.Fatal("rebalance should keep all three occupied", preview)
	}
	must(t, g.record("full", observation{status: 429, holds: map[string]time.Time{"opus": now.Add(time.Hour)}}, now))
	v = f.view(t)
	if !slices.Equal(v.Members["opus"], []string{"low", "another", "backup"}) || v.Members["sonnet"][1] != "full" {
		t.Fatal("model hold did not promote the next eligible priority", v.Members)
	}
	if got := splitTurn(g, "first", "opus", "", "local-test"); got != "p6" {
		t.Fatal("expected replacement for blocked pin", got)
	}
}
