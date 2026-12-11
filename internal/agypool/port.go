package agypool

import (
	"context"
	"time"

	"github.com/nklisch/peeragent/internal/accountpool"
	"github.com/nklisch/peeragent/internal/gemini"
)

// JobPort is the pool as one job's attempts see it: it implements
// gemini.Accounts.
type JobPort struct {
	Store    Store
	OnChoose func(account string) error
	Probe    func(ctx context.Context, account string, groups []string) (bool, error)
	Now      func() time.Time
}

var _ gemini.Accounts = JobPort{}

func (p JobPort) base() accountpool.JobPort {
	return accountpool.JobPort{
		Store:    p.Store.base(),
		OnChoose: p.OnChoose,
		Probe:    p.Probe,
		Now:      p.Now,
	}
}

func (p JobPort) now() time.Time {
	if p.Now != nil {
		return p.Now().UTC()
	}
	return time.Now().UTC()
}

// Next chooses the account for the job's next attempt, under pool.lock.
func (p JobPort) Next(ctx context.Context, ask gemini.Ask) (gemini.Account, *gemini.Refusal, error) {
	target, refusal, err := p.base().Next(ctx, accountpool.Ask{
		Job:    ask.Job,
		Model:  ask.Model,
		Tried:  ask.Tried,
		Prefer: ask.Prefer,
		Only:   ask.Only,
	})
	if err != nil || refusal != nil {
		return gemini.Account{}, toGeminiRefusal(refusal), err
	}
	return gemini.Account{Name: target.Name, GeminiDir: target.Dir}, nil, nil
}

// Record changes the pool's state by how an attempt ended.
func (p JobPort) Record(ctx context.Context, account, model string, attempt gemini.Attempt) error {
	return p.base().Record(ctx, account, model, toPoolOutcome(attempt.Outcome))
}

// RunningJobs reads the job index for running Gemini jobs that name an account
// and whose worker is alive.
func RunningJobs() (map[string][]RunningJob, error) {
	return accountpool.RunningJobsForAgent("gemini", gemini.QuotaGroup)
}
