package poolpage

import (
	"context"
	"sync"

	"github.com/nklisch/peeragent/internal/accountpool"
)

// prober reads idle accounts' quota while the page is open: each poll asks
// for the accounts that have no job running and no reading that counts, one
// probe per account at a time, in the background. The store keeps each
// account to its own rate, whoever asks.
type prober struct {
	probe func(ctx context.Context, account string) (bool, error)

	mu       sync.Mutex
	ctx      context.Context
	cancel   context.CancelFunc
	inFlight map[string]bool
	wg       sync.WaitGroup
}

func newProber(probe func(context.Context, string) (bool, error)) *prober {
	ctx, cancel := context.WithCancel(context.Background())
	return &prober{probe: probe, ctx: ctx, cancel: cancel, inFlight: map[string]bool{}}
}

// start ties the probes to the server's life.
func (p *prober) start(ctx context.Context) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.cancel()
	p.ctx, p.cancel = context.WithCancel(ctx)
}

// stop ends the probes in flight (each stops its agy) and waits for them.
func (p *prober) stop() {
	p.mu.Lock()
	p.cancel()
	p.mu.Unlock()
	p.wg.Wait()
}

// idle starts a probe for each enabled, signed-in account with no job
// running that is due one (accountpool.AccountStatus.QuotaProbeDue).
func (p *prober) idle(status accountpool.Status) {
	if p.probe == nil || !status.QuotaReadable {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.ctx.Err() != nil {
		return
	}
	for _, account := range status.Accounts {
		if !account.Enabled || account.SignIn != "signed_in" || len(account.Running) > 0 || p.inFlight[account.Name] || !account.QuotaProbeDue {
			continue
		}
		name, ctx := account.Name, p.ctx
		p.inFlight[name] = true
		p.wg.Add(1)
		go func() {
			defer p.wg.Done()
			_, _ = p.probe(ctx, name)
			p.mu.Lock()
			delete(p.inFlight, name)
			p.mu.Unlock()
		}()
	}
}
