package app

import (
	"context"
	"errors"
	"fmt"

	"github.com/nklisch/peeragent/internal/agypool"
	"github.com/nklisch/peeragent/internal/executil"
	"github.com/nklisch/peeragent/internal/gemini"
	"github.com/nklisch/peeragent/internal/input"
	"github.com/nklisch/peeragent/internal/jobs"
)

// execGemini runs a Gemini job on the account pool when one is set up. With
// no account in the pool, and for a resumed session that lives outside it,
// agy runs on its own default sign-in, as it always has.
func execGemini(ctx context.Context, delegation input.Delegation, opts gemini.Options) (executil.Result, error) {
	store, err := agypool.Open()
	if err != nil {
		return executil.Result{ExitCode: 1, FailureMessage: err.Error()}, err
	}
	configured, err := store.Configured()
	if err != nil {
		return executil.Result{ExitCode: 1, FailureMessage: err.Error()}, err
	}
	if !configured {
		if delegation.Account != "" {
			err := fmt.Errorf("--account %s: the Antigravity account pool has no accounts; add one with `peeragent agy-pool add NAME`", delegation.Account)
			return executil.Result{ExitCode: 2, FailureMessage: err.Error()}, err
		}
		return gemini.Exec(ctx, opts)
	}
	if delegation.Resume != "" && delegation.Account == "" && delegation.ResumeAccount == "" {
		return gemini.Exec(ctx, opts)
	}
	pooled := gemini.PoolOptions{Pin: delegation.Account, ResumeAccount: delegation.ResumeAccount}
	return gemini.ExecAccounts(ctx, opts, pooled, agypool.JobPort{Store: store, OnChoose: jobAccountRecorder(ctx, delegation.CWD)})
}

// jobAccountRecorder names the account a job runs on in its record and its
// index entry, which is where running jobs per account and a session's
// account are read from.
func jobAccountRecorder(ctx context.Context, cwd string) func(string) error {
	id := executil.JobID(ctx)
	if id == "" {
		return nil
	}
	store := jobs.NewStore(cwd)
	return func(account string) error {
		return store.WithJobLock(id, func() error {
			job, err := store.Load(id)
			if err != nil || jobs.IsTerminalStatus(job.Status) || job.Account == account {
				return err
			}
			job.Account = account
			if err := store.Save(job); err != nil {
				return err
			}
			_, err = jobs.WriteIndexedJob(jobs.JobIndexEntry(job))
			return err
		})
	}
}

// sessionAccount is the pool account a session lives on: the account of the
// session's latest job.
func sessionAccount(previous []jobs.Job) string {
	if len(previous) == 0 {
		return ""
	}
	latest := previous[0]
	for _, job := range previous[1:] {
		if job.CreatedAt.After(latest.CreatedAt) || job.CreatedAt.Equal(latest.CreatedAt) && job.ID > latest.ID {
			latest = job
		}
	}
	return latest.Account
}

// checkAccount refuses a launch pinned to an account the pool does not have.
func checkAccount(name string) error {
	if name == "" {
		return nil
	}
	store, err := agypool.Open()
	if err != nil {
		return err
	}
	cfg, _, err := store.Load()
	if err != nil {
		return err
	}
	if !cfg.Has(name) {
		if len(cfg.Accounts) == 0 {
			return errors.New("--account " + name + ": the Antigravity account pool has no accounts; add one with `peeragent agy-pool add NAME`")
		}
		return fmt.Errorf("--account %s: the Antigravity account pool has no account by that name; `peeragent agy-pool status` lists them", name)
	}
	return nil
}
