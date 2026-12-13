package poolpage

import (
	"context"
	"slices"
	"sync"

	"github.com/nklisch/peeragent/internal/accountpool"
	"github.com/nklisch/peeragent/internal/codexpool"
)

// prober runs at most one background read per account while the page is
// open. Codex can report live usage alongside a job. Other providers use
// their idle probe schedule.
type prober struct {
	codex bool
	probe func(ctx context.Context, account string) (bool, error)

	mu       sync.Mutex
	ctx      context.Context
	cancel   context.CancelFunc
	inFlight map[string]bool
	manual   map[string]bool
	wg       sync.WaitGroup
}

func newProber(probe func(context.Context, string) (bool, error)) *prober {
	ctx, cancel := context.WithCancel(context.Background())
	return &prober{probe: probe, ctx: ctx, cancel: cancel, inFlight: map[string]bool{}, manual: map[string]bool{}}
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

// begin marks account as having a manual usage read in flight. It returns
// false when an idle probe or another manual refresh is already running on
// that account.
func (p *prober) begin(name string) (func(), bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.inFlight[name] {
		return nil, false
	}
	p.inFlight[name] = true
	p.manual[name] = true
	var once sync.Once
	return func() {
		once.Do(func() {
			p.mu.Lock()
			delete(p.inFlight, name)
			delete(p.manual, name)
			p.mu.Unlock()
		})
	}, true
}

// activeManual returns the sorted account names with an active manual refresh.
func (p *prober) activeManual() []string {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.manual) == 0 {
		return nil
	}
	out := make([]string, 0, len(p.manual))
	for name := range p.manual {
		out = append(out, name)
	}
	slices.Sort(out)
	return out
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
		cooling := !account.CooldownUntil.IsZero() && status.Now.Before(account.CooldownUntil)
		waiting := !account.UsageRetryAt.IsZero() && status.Now.Before(account.UsageRetryAt)
		if cooling || waiting {
			continue
		}
		due := account.QuotaProbeDue && len(account.Running) == 0
		if p.codex && len(account.Groups) > 0 {
			g := account.Groups[0]
			last := account.QuotaProbedAt
			if g.Quota != nil && g.Quota.ReadAt.After(last) {
				last = g.Quota.ReadAt
			}
			if account.UsageFailedAt.After(last) {
				last = account.UsageFailedAt
			}
			due = codexpool.PageReadDue(last, account.ResetOptions, g.State == "spent", !account.UsageFailedAt.IsZero(), status.Now)
		}
		if !account.Enabled || account.SignIn != "signed_in" || p.inFlight[account.Name] || !due {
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
