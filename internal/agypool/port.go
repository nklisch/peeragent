package agypool

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/nklisch/peeragent/internal/executil"
	"github.com/nklisch/peeragent/internal/gemini"
	"github.com/nklisch/peeragent/internal/jobs"
)

// JobPort is the pool as one job's attempts see it: it implements
// gemini.Accounts.
type JobPort struct {
	Store Store
	// OnChoose names the job's account in its record and index entry. It
	// runs under pool.lock with the choice, so the pool and the job agree.
	OnChoose func(account string) error
	// Probe reads an idle account's quota before a choice (Store.ProbeQuota);
	// nil decides on what the pool already knows.
	Probe func(ctx context.Context, account string) (bool, error)
	// Now is the clock; nil is time.Now.
	Now func() time.Time
}

var _ gemini.Accounts = JobPort{}

func (p JobPort) now() time.Time {
	if p.Now != nil {
		return p.Now().UTC()
	}
	return time.Now().UTC()
}

// Next chooses the account for the job's next attempt, under pool.lock.
func (p JobPort) Next(ctx context.Context, ask gemini.Ask) (gemini.Account, *gemini.Refusal, error) {
	if err := ctx.Err(); err != nil {
		return gemini.Account{}, nil, err
	}
	p.probeBeforeChoice(ctx, ask)
	var decision Decision
	now := p.now()
	err := p.Store.Update(now, func(cfg *Config, st *State) ([]Event, error) {
		decision = Choose(*cfg, *st, Request{Model: ask.Model, Tried: ask.Tried, Prefer: ask.Prefer, Only: ask.Only}, now)
		group := gemini.QuotaGroup(ask.Model)
		if decision.Refusal != nil {
			if decision.Refusal.Kind != gemini.KindQuota || decision.Refusal.Scope != gemini.ScopePool {
				return nil, nil
			}
			return []Event{{At: now, Kind: EventPoolSpent, Group: group, Model: ask.Model, Job: ask.Job, Until: decision.Refusal.ResetsAt, Text: decision.Refusal.Message}}, nil
		}
		var events []Event
		*st, events = Take(*st, ask.Model, decision, ask.Job, now)
		if len(ask.Tried) > 0 {
			events = append(events, Event{At: now, Kind: EventHandedOff, Account: decision.Account, From: ask.Tried[len(ask.Tried)-1], Group: group, Model: ask.Model, Job: ask.Job})
		}
		if p.OnChoose != nil {
			if err := p.OnChoose(decision.Account); err != nil {
				return nil, fmt.Errorf("name the job's account: %w", err)
			}
		}
		return events, nil
	})
	if err != nil || decision.Refusal != nil {
		return gemini.Account{}, decision.Refusal, err
	}
	return gemini.Account{Name: decision.Account, GeminiDir: p.Store.AccountDir(decision.Account)}, nil, nil
}

// Record changes the pool's state by how an attempt ended. Outcomes the pool
// learns nothing from take no lock.
func (p JobPort) Record(ctx context.Context, account, model string, attempt gemini.Attempt) error {
	switch attempt.Outcome.Kind {
	case gemini.KindSuccess, gemini.KindQuota, gemini.KindSignIn, gemini.KindVerification, gemini.KindBusy:
	default:
		return nil
	}
	now := p.now()
	return p.Store.Update(now, func(cfg *Config, st *State) ([]Event, error) {
		if !cfg.Has(account) {
			return nil, nil
		}
		var events []Event
		*st, events = Observe(*st, account, model, attempt.Outcome, executil.JobID(ctx), now)
		return events, nil
	})
}

// RunningJobs reads the job index for running jobs that name an account and
// whose worker is alive.
func RunningJobs() (map[string][]RunningJob, error) {
	entries, err := jobs.IndexedJobs()
	if err != nil {
		return nil, err
	}
	running := map[string][]RunningJob{}
	for _, entry := range entries {
		if entry.Account == "" || entry.Status != jobs.StatusRunning || entry.Worker == nil || entry.Worker.Gone() {
			continue
		}
		running[entry.Account] = append(running[entry.Account], RunningJob{
			JobID: entry.ID, CWD: entry.CWD, Model: entry.Model, Group: gemini.QuotaGroup(entry.Model), StartedAt: entry.StartedAt,
		})
	}
	for _, list := range running {
		slices.SortFunc(list, func(a, b RunningJob) int { return a.StartedAt.Compare(b.StartedAt) })
	}
	return running, nil
}

// probeBeforeChoice reads the quota of the accounts a choice turns on, when
// they are idle and what the pool knows of them is stale: the account the
// choice keeps (so a group leaves it before it runs dry), or, when the group
// moves, every account it could move to (so the move goes by agy's resets).
// Each probe keeps to its own rate; together they wait at most choose.
func (p JobPort) probeBeforeChoice(ctx context.Context, ask gemini.Ask) {
	if p.Probe == nil || !QuotaReadable() {
		return
	}
	cfg, st, err := p.Store.Load()
	if err != nil {
		return
	}
	now := p.now()
	req := Request{Model: ask.Model, Tried: ask.Tried, Prefer: ask.Prefer, Only: ask.Only}
	decision := Choose(cfg, st, req, now)
	if decision.Refusal != nil {
		return
	}
	targets := []string{decision.Account}
	if decision.Reason == ReasonNext {
		tried := map[string]bool{}
		for _, name := range ask.Tried {
			tried[name] = true
		}
		_, candidates := automaticCandidates(cfg, st, gemini.QuotaGroup(ask.Model), tried, now)
		targets = targets[:0]
		for _, account := range candidates {
			targets = append(targets, account.Name)
		}
	}
	running, err := runningJobs()
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, quotaLimits.choose)
	defer cancel()
	var wg sync.WaitGroup
	for _, name := range targets {
		if len(running[name]) > 0 || !probeDue(st, name, now) {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = p.Probe(ctx, name)
		}()
	}
	wg.Wait()
}
