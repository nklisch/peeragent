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
	PerSession int   `json:"per_session"`
	Sessions   int   `json:"sessions"`
	Active     int   `json:"active"`
	Waiting    int   `json:"waiting"`
	Completed  int64 `json:"completed"`
	Limited    int64 `json:"limited"`
}

type trafficCounters struct {
	completed, limited atomic.Int64
}

// Keep a queue only as long as it has requests. Anonymous requests
// share the empty key. Waiting and canceled requests also own references.
type sessionSlots struct {
	mu     sync.Mutex
	queues map[string]*sessionQueue
}

type sessionQueue struct {
	active chan struct{}
	refs   int
}

func (s *sessionSlots) acquire(ctx context.Context, session string) func() {
	s.mu.Lock()
	if s.queues == nil {
		s.queues = make(map[string]*sessionQueue)
	}
	q := s.queues[session]
	if q == nil {
		q = &sessionQueue{active: make(chan struct{}, requestsPerSession)}
		s.queues[session] = q
	}
	q.refs++
	s.mu.Unlock()

	drop := func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		q.refs--
		if q.refs == 0 {
			delete(s.queues, session)
		}
	}
	select {
	case q.active <- struct{}{}:
		return func() { <-q.active; drop() }
	case <-ctx.Done():
		drop()
		return nil
	}
}

func (g *gateway) counts() Traffic {
	g.slots.mu.Lock()
	defer g.slots.mu.Unlock()
	t := Traffic{PID: os.Getpid(), PerSession: requestsPerSession, Sessions: len(g.slots.queues),
		Completed: g.traffic.completed.Load(), Limited: g.traffic.limited.Load()}
	for _, q := range g.slots.queues {
		active := len(q.active)
		t.Active += active
		t.Waiting += q.refs - active
	}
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
