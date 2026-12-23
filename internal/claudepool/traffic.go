package claudepool

import (
	"context"
	"encoding/json"
	"os"
	"sync/atomic"
	"time"

	"github.com/nklisch/peeragent/internal/jobs"
)

// Traffic describes the gateway process, without account or session details.
// Completed turns and upstream rate limits count from process start.
type Traffic struct {
	PID       int   `json:"pid"`
	Limit     int   `json:"limit"`
	Active    int   `json:"active"`
	Waiting   int64 `json:"waiting"`
	Completed int64 `json:"completed"`
	Limited   int64 `json:"limited"`
}

type trafficCounters struct {
	waiting, completed, limited atomic.Int64
}

func (g *gateway) counts() Traffic {
	return Traffic{PID: os.Getpid(), Limit: cap(g.slots), Active: len(g.slots),
		Waiting: g.traffic.waiting.Load(), Completed: g.traffic.completed.Load(), Limited: g.traffic.limited.Load()}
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
