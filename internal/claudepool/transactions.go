package claudepool

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nklisch/peeragent/internal/accountpool"
	"github.com/nklisch/peeragent/internal/jobs"
)

// The gateway answers from memory. Each write of the pool syncs its database
// to disk, which takes seconds on a busy one, so no request waits for a write
// that is not its own:
//   - every change applies at once to what this process reads (pending);
//   - an ordinary answer's readings reach the disk with the next write,
//     saveEvery at the latest, and a crash loses only those;
//   - a limit or a sign-in stop is written before its request goes on.
//
// Changes that arrive together share one write. Another process's change is
// seen by the files' stamp. Credentials are never kept here.
type transactions struct {
	// disk is held by the one read or write of the files at a time.
	disk    sync.Mutex
	mu      sync.Mutex
	read    func() (readSnapshot, error)
	write   *changes
	pending []change
	// saved is the pool as last read or written, valid with loaded, and
	// current while the files still carry stamp or this process writes.
	saved   poolSnapshot
	stamp   string
	loaded  bool
	writing bool
	writes  int // how many writes have reached saved
}

// change must be safe to apply twice: it can be seen in memory and on disk.
type change = func(*accountpool.Config, *accountpool.State)

// pendingMost bounds what waits while the disk refuses writes.
const pendingMost = 2000

// saveEvery is how long an ordinary answer's readings wait in memory.
const saveEvery = 10 * time.Second

type changes struct {
	now    time.Time
	commit func() error
}

// readSnapshot is the pool as a read found it, after that many writes.
type readSnapshot struct {
	poolSnapshot
	writes int
}

type poolSnapshot struct {
	cfg accountpool.Config
	st  accountpool.State
}

func (g *gateway) load() (accountpool.Config, accountpool.State, error) {
	q := &g.transactions
	q.mu.Lock()
	if q.writing && q.loaded {
		v := q.withPending(q.saved)
		q.mu.Unlock()
		return v.cfg, v.st, nil
	}
	if q.read == nil {
		q.read = sync.OnceValues(func() (readSnapshot, error) {
			q.disk.Lock()
			defer q.disk.Unlock()
			q.mu.Lock()
			q.read = nil
			saved, stamp, loaded := readSnapshot{q.saved, q.writes}, q.stamp, q.loaded
			q.mu.Unlock()
			// Stamped before the read, so a write during it is seen next time.
			now := g.store.stamp()
			if loaded && now != "" && now == stamp {
				return saved, nil
			}
			cfg, st, err := g.store.Load()
			if loaded && errors.Is(err, jobs.ErrLockBusy) {
				return saved, nil // another process writes: its change comes later
			}
			v := readSnapshot{poolSnapshot{cfg, st}, saved.writes} // No write is saved while this holds the disk.
			q.mu.Lock()
			q.saved, q.stamp, q.loaded = v.poolSnapshot, now, err == nil
			q.mu.Unlock()
			return v, err
		})
	}
	read := q.read
	q.mu.Unlock()
	got, err := read()
	v := got.poolSnapshot
	if err == nil {
		q.mu.Lock()
		if q.writes != got.writes {
			v = q.saved // A write took what was pending meanwhile, a rate limit or a sign-in stop among it.
		}
		v = q.withPending(v)
		q.mu.Unlock()
	}
	return v.cfg, v.st, err
}

func (q *transactions) withPending(v poolSnapshot) poolSnapshot {
	if len(q.pending) > 0 {
		v.st = v.st.Clone()
		for _, change := range q.pending {
			change(&v.cfg, &v.st)
		}
	}
	return v
}

// stamp changes whenever a file of the pool does; empty when one cannot be read.
func (s Store) stamp() string {
	var out strings.Builder
	for _, name := range []string{"pool.json", "state.json", "prime.json", "pool.sqlite"} {
		info, err := os.Stat(s.Path(name))
		switch {
		case err == nil:
			fmt.Fprint(&out, info.ModTime().UnixNano(), " ", info.Size(), " ")
		case errors.Is(err, os.ErrNotExist):
			out.WriteString("- ")
		default:
			return ""
		}
	}
	return out.String()
}

func (q *transactions) add(op change) {
	q.pending = append(q.pending, op)
	if n := len(q.pending) - pendingMost; n > 0 && !q.writing {
		q.pending = slices.Clone(q.pending[n:])
	}
}

// later applies a change here now and leaves the disk to the next write.
func (g *gateway) later(op change) error {
	if g.saveEvery == 0 {
		return g.update(time.Now().UTC(), op)
	}
	q := &g.transactions
	q.mu.Lock()
	defer q.mu.Unlock()
	q.add(op)
	return nil
}

// update applies a change here now and returns once it is on disk, with every
// change before it, in arrival order.
func (g *gateway) update(now time.Time, op change) error {
	q := &g.transactions
	q.mu.Lock()
	q.add(op)
	commit := g.writeLocked(now)
	q.mu.Unlock()
	return commit()
}

// flush writes what waits in memory.
func (g *gateway) flush() {
	q := &g.transactions
	q.mu.Lock()
	if len(q.pending) == 0 {
		q.mu.Unlock()
		return
	}
	commit := g.writeLocked(time.Now().UTC())
	q.mu.Unlock()
	if commit() != nil {
		log.Print("Claude gateway could not save routing state")
	}
}

// writeLocked joins or prepares the write that will take all of pending.
func (g *gateway) writeLocked(now time.Time) func() error {
	q := &g.transactions
	b := q.write
	if b == nil {
		b = &changes{}
		b.commit = sync.OnceValue(func() error {
			q.disk.Lock()
			defer q.disk.Unlock()
			q.mu.Lock()
			q.write, q.writing = nil, true
			ops, at := slices.Clone(q.pending), b.now
			q.mu.Unlock()
			var written poolSnapshot
			err := g.store.Update(at, func(cfg *accountpool.Config, st *accountpool.State) ([]accountpool.Event, error) {
				*st = st.Clone()
				for _, change := range ops {
					change(cfg, st)
				}
				written = poolSnapshot{*cfg, st.Clone()}
				return nil, nil
			})
			q.mu.Lock()
			q.writing = false
			if err == nil {
				q.pending = slices.Clone(q.pending[len(ops):])
				// Good until the next read, which finds a new stamp.
				q.saved, q.stamp, q.loaded = written, "", true
				q.writes++
			}
			q.mu.Unlock()
			return err
		})
		q.write = b
	}
	if now.After(b.now) {
		b.now = now
	}
	return b.commit
}

func (g *gateway) save(ctx context.Context) {
	for g.saveEvery > 0 && pause(ctx, g.saveEvery) {
		g.flush()
	}
}
