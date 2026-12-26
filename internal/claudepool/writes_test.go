package claudepool

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/nklisch/peeragent/internal/accountpool"
	"github.com/nklisch/peeragent/internal/jobs"
)

// An ordinary answer waits for no write: it is served while another process
// holds the pool's lock, and what it taught routes the next request at once
// and reaches the disk with the next write. A limit is still written at once.
func TestAnswersDoNotWaitForThePoolsDisk(t *testing.T) {
	f := active(t)
	used := "0.1"
	limited := false
	g := f.gateway(t, func(w http.ResponseWriter, r *http.Request) {
		if limited {
			w.Header().Set(unified+"5h-status", "rejected")
			w.Header().Set(unified+"5h-reset", fmt.Sprint(time.Now().Add(time.Hour).Unix()))
			w.WriteHeader(429)
			return
		}
		w.Header().Set(unified+"5h-utilization", used)
		fmt.Fprint(w, "{}")
	})
	g.saveEvery = time.Hour
	s := httptest.NewServer(g)
	defer s.Close()
	turn(t, s.URL, "opus", "local-test", "", 200)
	before := g.store.stamp()
	used = "0.7"
	must(t, jobs.WithFileLock(f.Path("pool.lock"), func() error {
		start := time.Now()
		turn(t, s.URL, "opus", "local-test", "", 200)
		// Even behind this process's own write, which waits for the lock here.
		go g.flush()
		time.Sleep(100 * time.Millisecond)
		turn(t, s.URL, "opus", "local-test", "", 200)
		if took := time.Since(start); took > 2*time.Second {
			t.Fatalf("the answer waited %v for the lock", took)
		}
		return nil
	}))
	if g.store.stamp() != before {
		t.Fatal("an ordinary answer wrote to disk")
	}
	served := ""
	left := func(st accountpool.State) float64 {
		for _, w := range st.Account(served).Groups[general].Quota.Windows {
			if w.Window == "5h" {
				return w.Fraction
			}
		}
		return -1
	}
	_, st, err := g.load()
	must(t, err)
	served = st.Active[general]
	if got := left(st); served == "" || got < .29 || got > .31 {
		t.Fatalf("the next request sees %v left and routes %v", got, st.Active)
	}
	g.flush()
	_, st, err = f.Load()
	must(t, err)
	if got := left(st); got < .29 || got > .31 || st.Active[general] != served || len(g.transactions.pending) != 0 {
		t.Fatalf("saved %v left, routes %v", got, st.Active)
	}
	limited = true
	turn(t, s.URL, "opus", "local-test", "", 429)
	_, st, err = f.Load()
	must(t, err)
	if !st.Account(served).Groups[general].HeldUntil.After(time.Now()) {
		t.Fatal("a limit was not written at once")
	}
	// Another process's change is seen on the next request.
	must(t, f.Update(time.Now(), func(c *accountpool.Config, _ *accountpool.State) ([]accountpool.Event, error) {
		c.Accounts[0].Enabled = false
		return nil, nil
	}))
	if cfg, _, err := g.load(); err != nil || cfg.Accounts[0].Enabled {
		t.Fatal("kept an old configuration", err)
	}
}

// A read that found the pool before a write, and answers after it, still tells what that write took to disk.
func TestAReadBesideAWriteLosesNoChange(t *testing.T) {
	f := active(t)
	g := f.gateway(t, func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "{}") })
	g.saveEvery = time.Hour
	_, _, err := g.load()
	must(t, err)
	q := &g.transactions
	q.mu.Lock()
	q.read = func() (readSnapshot, error) {
		q.mu.Lock()
		q.read = nil
		found := readSnapshot{q.saved, q.writes}
		q.pending = append(q.pending, func(c *accountpool.Config, _ *accountpool.State) { c.Accounts[0].Enabled = false })
		q.mu.Unlock()
		g.flush()
		return found, nil
	}
	q.mu.Unlock()
	if cfg, _, err := g.load(); err != nil || cfg.Accounts[0].Enabled || len(q.pending) != 0 {
		t.Fatalf("the change was lost: %v, %d pending", err, len(q.pending))
	}
}
