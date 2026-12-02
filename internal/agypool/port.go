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
	// Probe reads an idle account's quota for groups before a choice
	// (Store.ProbeQuotaFor); nil decides on what the pool already knows.
	Probe func(ctx context.Context, account string, groups []string) (bool, error)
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

// Next chooses the account for the job's next attempt, under pool.lock. When
// the choice falls on an account a quota probe is reading, it waits for the
// probe to end and chooses again, probing first what the new choice turns on
// (another process's probe may have found the account empty): the probe's
// agy and the job's never run at once on one account. The probing before
// each choice shares one budget, choose.
func (p JobPort) Next(ctx context.Context, ask gemini.Ask) (gemini.Account, *gemini.Refusal, error) {
	if err := ctx.Err(); err != nil {
		return gemini.Account{}, nil, err
	}
	preflight, cancel := context.WithTimeout(ctx, quotaLimits.choose)
	defer cancel()
	probed := map[string]bool{}
	for {
		p.probeBeforeChoice(preflight, ask, probed)
		account, refusal, probing, err := p.next(ask)
		if err != nil || probing.IsZero() {
			return account, refusal, err
		}
		wait := time.NewTimer(min(probeWaitStep, max(time.Until(probing), time.Millisecond)))
		select {
		case <-ctx.Done():
			wait.Stop()
			return gemini.Account{}, nil, ctx.Err()
		case <-wait.C:
		}
	}
}

// probeWaitStep is how often a job waiting on a probe looks again.
const probeWaitStep = 200 * time.Millisecond

// next is one locked choice; probing is set, and nothing taken, when the
// choice is an account a probe is reading.
func (p JobPort) next(ask gemini.Ask) (gemini.Account, *gemini.Refusal, time.Time, error) {
	var decision Decision
	var probing time.Time
	now := p.now()
	err := p.Store.Update(now, func(cfg *Config, st *State) ([]Event, error) {
		decision = Choose(*cfg, *st, Request{Model: ask.Model, Tried: ask.Tried, Prefer: ask.Prefer, Only: ask.Only}, now)
		if decision.Refusal == nil {
			if probing = st.account(decision.Account).probing(now); !probing.IsZero() {
				return nil, nil
			}
		}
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
	if err != nil || decision.Refusal != nil || !probing.IsZero() {
		return gemini.Account{}, decision.Refusal, probing, err
	}
	return gemini.Account{Name: decision.Account, GeminiDir: p.Store.AccountDir(decision.Account)}, nil, time.Time{}, nil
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
// they are idle and the pool has no reading of the job's group that counts:
// the account the choice keeps (so a group leaves it before it runs dry), or,
// when the group moves, every account it could move to (so the move goes by
// agy's resets). A probe can change the choice, so it is made again after
// each round, until no account it turns on is due, each probed at most once,
// within the budget of ctx. Each probe keeps to its own rate and claims its account
// under the lock (Store.ProbeQuotaFor).
func (p JobPort) probeBeforeChoice(ctx context.Context, ask gemini.Ask, probed map[string]bool) {
	if p.Probe == nil || !QuotaReadable() {
		return
	}
	group := gemini.QuotaGroup(ask.Model)
	groups := []string{group}
	req := Request{Model: ask.Model, Tried: ask.Tried, Prefer: ask.Prefer, Only: ask.Only}
	tried := map[string]bool{}
	for _, name := range ask.Tried {
		tried[name] = true
	}
	for ctx.Err() == nil {
		cfg, st, err := p.Store.Load()
		if err != nil {
			return
		}
		now := p.now()
		decision := Choose(cfg, st, req, now)
		var targets []string
		if decision.Refusal != nil {
			if req.Only == "" {
				// Before refusing on a stagger hold, probe any unread slot-held
				// account in case its weekly window already started outside peeragent.
				for _, account := range enabledAutomatic(cfg) {
					if !tried[account.Name] && !slotHoldUntil(cfg, st, group, account.Name, now).IsZero() {
						targets = append(targets, account.Name)
					}
				}
			}
			if len(targets) == 0 {
				return
			}
		} else {
			targets = []string{decision.Account}
			if decision.Reason == ReasonNext {
				_, candidates := automaticCandidates(cfg, st, group, tried, now)
				targets = targets[:0]
				for _, account := range candidates {
					targets = append(targets, account.Name)
				}
			}
		}
		var due []string
		for _, name := range targets {
			if !probed[name] && probeDue(st, name, groups, now) {
				due = append(due, name)
			}
		}
		if len(due) == 0 {
			return
		}
		var wg sync.WaitGroup
		for _, name := range due {
			probed[name] = true
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, _ = p.Probe(ctx, name, groups)
			}()
		}
		// Each probe ends with ctx, but its claim's index read does not: the
		// choice waits no longer than the budget. A probe left running keeps
		// its reservation, which the choice then waits on.
		finished := make(chan struct{})
		go func() { wg.Wait(); close(finished) }()
		select {
		case <-finished:
		case <-ctx.Done():
			return
		}
	}
}
