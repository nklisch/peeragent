package app

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/nklisch/peeragent/internal/jobs"
)

// heavyHub asks one `heavy wait` for the heavy jobs of every wait in this
// process. It returns when the first of them ends, so a process starts for each
// end and each newly parked job, however many wait.
type heavyHub struct {
	run func(context.Context, string, string, ...string) (int, string, string)
	say func(string)

	mu     sync.Mutex
	wanted map[string]int
	known  map[string]heavyAnswer
	news   chan struct{} // closed and replaced with each answer
	added  chan struct{}
}

var (
	hubLongest = 10 * time.Minute
	hubGather  = time.Second // Jobs parked together share one start.
	hubRetry   = 5 * time.Second
)

func newHeavyHub(run func(context.Context, string, string, ...string) (int, string, string), say func(string)) *heavyHub {
	return &heavyHub{run: run, say: say, wanted: make(map[string]int), known: make(map[string]heavyAnswer),
		news: make(chan struct{}), added: make(chan struct{}, 1)}
}

// ask returns what is known of the members once one of them has ended, or after longest.
func (h *heavyHub) ask(ctx context.Context, members []jobs.WaitMember, longest time.Duration) map[string]heavyAnswer {
	h.want(members, 1)
	defer h.want(members, -1)
	late := time.NewTimer(longest)
	defer late.Stop()
	for {
		answers, ended, news := h.read(members)
		if ended {
			return answers
		}
		select {
		case <-ctx.Done():
			return nil
		case <-late.C:
			return answers
		case <-news:
		}
	}
}

func (h *heavyHub) want(members []jobs.WaitMember, by int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, m := range members {
		if h.wanted[m.Handle] += by; h.wanted[m.Handle] > 0 {
			continue
		}
		delete(h.wanted, m.Handle)
	}
	if by > 0 {
		select {
		case h.added <- struct{}{}:
		default:
		}
	}
}

func (h *heavyHub) read(members []jobs.WaitMember) (answers map[string]heavyAnswer, ended bool, news <-chan struct{}) {
	h.mu.Lock()
	defer h.mu.Unlock()
	answers = make(map[string]heavyAnswer, len(members))
	for _, m := range members {
		if a, ok := h.known[m.Handle]; ok {
			answers[m.Handle] = a
			ended = ended || a.ended()
		}
	}
	return answers, ended, h.news
}

// open lists the wanted handles nobody has seen the end of. An end is kept
// until a round finds that nobody wants it any more, so a job whose follower
// asks again in the next second is not asked of heavy twice.
func (h *heavyHub) open() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	for handle := range h.known {
		if h.wanted[handle] == 0 {
			delete(h.known, handle)
		}
	}
	var out []string
	for handle := range h.wanted {
		if a, ok := h.known[handle]; !ok || !a.ended() {
			out = append(out, handle)
		}
	}
	sort.Strings(out)
	return out
}

func (h *heavyHub) learn(answers ...heavyAnswer) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, a := range answers {
		h.known[a.Handle] = a
	}
	close(h.news)
	h.news = make(chan struct{})
}

func (h *heavyHub) watch(ctx context.Context) {
	quiet := false
	for ctx.Err() == nil {
		handles := h.open()
		if len(handles) == 0 {
			select {
			case <-ctx.Done():
			case <-h.added:
				time.Sleep(hubGather)
			}
			continue
		}
		round, end := context.WithTimeout(ctx, hubLongest+time.Minute)
		go h.endOnNew(round, end, handles)
		_, out, stderr := h.run(round, "", "heavy", append([]string{"wait", "--json", "--longest", heavyDuration(hubLongest)}, handles...)...)
		interrupted := round.Err() != nil
		end()
		if interrupted {
			continue // a job was added, or this process ends
		}
		var result heavyWaitResult
		err := json.Unmarshal([]byte(out), &result)
		cause := result.Contract.Cause
		if err == nil && result.Contract.Kind == "Refused" && cause.Source == RunnerHeavy && (cause.Code == "not_found" || cause.Code == "wait_refused") {
			refused := cause.Facts.Handle
			if refused == "" && len(handles) == 1 {
				refused = handles[0]
			}
			if refused != "" {
				h.learn(heavyAnswer{Handle: refused, Verdict: "lost", State: cause.Code, Detail: cause.Facts.Message})
				continue
			}
		}
		if err != nil || len(result.Handles) == 0 {
			if !quiet {
				h.say(strings.TrimSpace("heavy scheduler unavailable or gave no answer, still waiting. " + firstLine(cause.Facts.Message+stderr)))
				quiet = true
			}
			select {
			case <-ctx.Done():
			case <-time.After(hubRetry):
			}
			continue
		}
		quiet = false
		h.learn(result.Handles...)
	}
}

// heavyDuration writes a duration as heavy reads it: whole seconds, never Go's "10m0s".
func heavyDuration(d time.Duration) string { return fmt.Sprintf("%ds", int(d.Seconds())) }

// endOnNew ends the round when a job is wanted that it does not wait for.
func (h *heavyHub) endOnNew(round context.Context, end context.CancelFunc, handles []string) {
	asked := make(map[string]bool, len(handles))
	for _, handle := range handles {
		asked[handle] = true
	}
	for {
		select {
		case <-round.Done():
			return
		case <-h.added:
		}
		for _, handle := range h.open() {
			if !asked[handle] {
				time.Sleep(hubGather)
				end()
				return
			}
		}
	}
}
