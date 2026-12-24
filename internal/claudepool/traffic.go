package claudepool

import (
	"context"
	"encoding/json"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nklisch/peeragent/internal/jobs"
)

// Traffic describes the gateway process, without account or session details.
// Completed turns and upstream rate limits count from process start.
type Traffic struct {
	PID        int   `json:"pid"`
	PerAccount int   `json:"per_account"`
	PerSession int   `json:"per_session"`
	Sessions   int   `json:"sessions"`
	Active     int   `json:"active"`
	Waiting    int   `json:"waiting"`
	Completed  int64 `json:"completed"`
	Limited    int64 `json:"limited"`
	// CompressRefused says Anthropic refused a compressed request since start,
	// so this process sends every request uncompressed.
	CompressRefused bool `json:"compress_refused,omitempty"`
}

type trafficCounters struct {
	completed, limited atomic.Int64
}

// Keep a queue only as long as it has requests. Anonymous requests
// share the empty key. Waiting and canceled requests also own references.
type requestSlots struct {
	mu     sync.Mutex
	queues map[string]*requestQueue
}

type requestQueue struct {
	active chan struct{}
	refs   int
}

func (s *requestSlots) acquire(ctx context.Context, key string, limit int) (func(), bool) {
	s.mu.Lock()
	if s.queues == nil {
		s.queues = make(map[string]*requestQueue)
	}
	q := s.queues[key]
	if q == nil {
		q = &requestQueue{active: make(chan struct{}, limit)}
		s.queues[key] = q
	}
	q.refs++
	s.mu.Unlock()

	drop := func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		q.refs--
		if q.refs == 0 {
			delete(s.queues, key)
		}
	}
	release := func() { <-q.active; drop() }
	select {
	case q.active <- struct{}{}:
		return release, false
	default:
	}
	select {
	case q.active <- struct{}{}:
		return release, true
	case <-ctx.Done():
		drop()
		return nil, true
	}
}

func (g *gateway) counts() Traffic {
	g.slots.mu.Lock()
	defer g.slots.mu.Unlock()
	t := Traffic{PID: os.Getpid(), PerSession: requestsPerSession, PerAccount: requestsPerAccount, Sessions: len(g.slots.queues),
		Completed: g.traffic.completed.Load(), Limited: g.traffic.limited.Load(), CompressRefused: g.compressRefused.Load()}
	for _, q := range g.slots.queues {
		active := len(q.active)
		t.Active += active
		t.Waiting += q.refs - active
	}
	// Requests waiting on an account already hold a session slot.
	g.accounts.mu.Lock()
	for _, q := range g.accounts.queues {
		waiting := q.refs - len(q.active)
		t.Active -= waiting
		t.Waiting += waiting
	}
	g.accounts.mu.Unlock()
	return t
}

const trafficFile = "gateway-traffic.json"

// Match the page poll interval. No disk or pool lock on the request path.
func (g *gateway) reportTraffic(ctx context.Context) {
	var last Traffic
	for ctx.Err() == nil {
		if current := g.counts(); current != last {
			data, err := json.Marshal(current)
			if err == nil && jobs.AtomicWriteFile(g.store.Path(trafficFile), data, 0600) == nil {
				last = current
			}
		}
		if !pause(ctx, 2*time.Second) {
			return
		}
	}
}

func (s Store) traffic(pid int) *Traffic {
	var t Traffic
	data, err := os.ReadFile(s.Path(trafficFile))
	if err != nil || json.Unmarshal(data, &t) != nil || t.PID != pid {
		return nil
	}
	return &t
}
