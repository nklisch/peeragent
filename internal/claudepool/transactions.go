package claudepool

import (
	"sync"
	"time"

	"github.com/nklisch/peeragent/internal/accountpool"
)

// A burst of turns otherwise opens SQLite and competes for the same file
// lock three times per turn. Group requests only until the previous disk
// operation ends. Every group still uses the store's cross-process lock.
// No saved snapshot or credentials survive for reuse by later groups.
type transactions struct {
	disk  sync.Mutex
	mu    sync.Mutex
	read  func() (poolSnapshot, error)
	write *changes
}

type changes struct {
	now    time.Time
	ops    []func(*accountpool.Config, *accountpool.State)
	commit func() error
}

func (g *gateway) load() (accountpool.Config, accountpool.State, error) {
	q := &g.transactions
	q.mu.Lock()
	if q.read == nil {
		q.read = sync.OnceValues(func() (poolSnapshot, error) {
			q.disk.Lock()
			defer q.disk.Unlock()
			q.mu.Lock()
			q.read = nil
			q.mu.Unlock()
			cfg, st, err := g.store.Load()
			return poolSnapshot{cfg, st}, err
		})
	}
	read := q.read
	q.mu.Unlock()
	v, err := read()
	return v.cfg, v.st, err
}

type poolSnapshot struct {
	cfg accountpool.Config
	st  accountpool.State
}

// Apply observations in arrival order. A failed transaction fails every
// member. No response proceeds until its provider holds are durable.
func (g *gateway) update(now time.Time, op func(*accountpool.Config, *accountpool.State)) error {
	q := &g.transactions
	q.mu.Lock()
	b := q.write
	if b == nil {
		b = &changes{}
		b.commit = sync.OnceValue(func() error {
			q.disk.Lock()
			defer q.disk.Unlock()
			q.mu.Lock()
			q.write = nil
			q.mu.Unlock()
			return g.store.Update(b.now, func(cfg *accountpool.Config, st *accountpool.State) ([]accountpool.Event, error) {
				*st = st.Clone()
				for _, change := range b.ops {
					change(cfg, st)
				}
				return nil, nil
			})
		})
		q.write = b
	}
	if now.After(b.now) {
		b.now = now
	}
	b.ops = append(b.ops, op)
	q.mu.Unlock()
	return b.commit()
}
