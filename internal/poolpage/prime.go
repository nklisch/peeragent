package poolpage

import (
	"context"
	"log"
	"sync"
	"time"

	"github.com/nklisch/peeragent/internal/agypool"
	"github.com/nklisch/peeragent/internal/codexpool"
)

const defaultPrimeInterval = time.Minute

// primer runs the pool's staggered priming loop while `agy-pool serve` is
// running, whether or not the web page is open. It checks every quota group on
// each tick and primes at most one account at a time.
type primer struct {
	store      agypool.Store
	codexStore *codexpool.Store
	now        func() time.Time
	probe      func(ctx context.Context, account string, groups []string) (bool, error)
	run        func(ctx context.Context, account, group string) error
	codexProbe func(ctx context.Context, account string, groups []string) (bool, error)
	codexRun   func(ctx context.Context, account, group string) error
	logf       func(format string, args ...any)
	interval   time.Duration

	mu     sync.Mutex
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

func newPrimer(opts Options) *primer {
	interval := opts.PrimeInterval
	if interval <= 0 {
		interval = defaultPrimeInterval
	}
	logf := opts.Log
	if logf == nil {
		logf = log.Printf
	}
	return &primer{
		store:      opts.Store,
		codexStore: opts.CodexStore,
		now:        opts.Now,
		probe:      opts.PrimeProbe,
		run:        opts.Prime,
		codexProbe: opts.CodexPrimeProbe,
		codexRun:   opts.CodexPrime,
		logf:       logf,
		interval:   interval,
	}
}

// start runs the priming loop until ctx ends or stop is called.
func (p *primer) start(ctx context.Context) {
	agyActive := p.run != nil && agypool.QuotaReadable()
	codexActive := p.codexStore != nil && p.codexRun != nil && codexpool.QuotaReadable()
	if !agyActive && !codexActive {
		return
	}
	p.mu.Lock()
	if p.cancel != nil {
		p.cancel()
	}
	loopCtx, cancel := context.WithCancel(ctx)
	p.cancel = cancel
	p.wg.Add(1)
	p.mu.Unlock()

	go func() {
		defer p.wg.Done()
		p.tick(loopCtx)
		ticker := time.NewTicker(p.interval)
		defer ticker.Stop()
		for {
			select {
			case <-loopCtx.Done():
				return
			case <-ticker.C:
				p.tick(loopCtx)
			}
		}
	}()
}

// stop cancels any priming job in flight and waits for the loop to exit.
func (p *primer) stop() {
	p.mu.Lock()
	if p.cancel != nil {
		p.cancel()
	}
	p.mu.Unlock()
	p.wg.Wait()
}

// tick checks each quota group once and runs any due priming job.
func (p *primer) tick(ctx context.Context) {
	if p.run != nil && agypool.QuotaReadable() {
		for _, group := range agypool.Groups {
			if ctx.Err() != nil {
				return
			}
			account, _, err := p.store.PrimeNext(ctx, group, p.now, p.probe, p.run)
			if err != nil && ctx.Err() == nil {
				if account != "" {
					p.logf("agy-pool prime (%s, %s): %v", group, account, err)
				} else {
					p.logf("agy-pool prime (%s): %v", group, err)
				}
			}
		}
	}
	if p.codexStore != nil && p.codexRun != nil && codexpool.QuotaReadable() {
		for _, group := range codexpool.Groups {
			if ctx.Err() != nil {
				return
			}
			account, _, err := p.codexStore.PrimeNext(ctx, group, p.now, p.codexProbe, p.codexRun)
			if err != nil && ctx.Err() == nil {
				if account != "" {
					p.logf("codex-pool prime (%s, %s): %v", group, account, err)
				} else {
					p.logf("codex-pool prime (%s): %v", group, err)
				}
			}
		}
	}
}
