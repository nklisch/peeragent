package app

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"

	"github.com/nklisch/peeragent/internal/accountpool"
	"github.com/nklisch/peeragent/internal/agent"
	"github.com/nklisch/peeragent/internal/agypool"
	"github.com/nklisch/peeragent/internal/codex"
	"github.com/nklisch/peeragent/internal/codexpool"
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
	store = store.ForLaunch(ctx)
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
	pooled := gemini.PoolOptions{Pin: delegation.Account, ResumeAccount: delegation.ResumeAccount, Handoff: handoffFor(ctx, delegation)}
	return gemini.ExecAccounts(ctx, opts, pooled, agypool.JobPort{Store: store, OnChoose: jobAccountRecorder(ctx, delegation.CWD), Probe: store.ProbeQuotaFor})
}

// execCodex runs a Codex job on the Codex account pool when one is set up (or
// auto-adopted from the user's existing Codex sign-in). With no account in the
// pool, codex runs on its own default sign-in.
func execCodex(ctx context.Context, delegation input.Delegation, opts codex.Options) (executil.Result, error) {
	store, err := codexpool.Open()
	if err != nil {
		return executil.Result{ExitCode: 1, FailureMessage: err.Error()}, err
	}
	store = store.ForLaunch(ctx)
	if _, err := store.EnsureAdopted(); err != nil {
		return executil.Result{ExitCode: 1, FailureMessage: err.Error()}, err
	}
	cfg, _, err := store.Load()
	if err != nil {
		return executil.Result{ExitCode: 1, FailureMessage: err.Error()}, err
	}
	if len(cfg.Accounts) == 0 {
		if delegation.Account != "" {
			err := fmt.Errorf("--account %s: the Codex account pool has no accounts; add one with `peeragent codex-pool add NAME`", delegation.Account)
			return executil.Result{ExitCode: 2, FailureMessage: err.Error()}, err
		}
		return codex.Exec(ctx, opts)
	}
	resumeAccount := delegation.ResumeAccount
	if delegation.Resume != "" && delegation.Account == "" && resumeAccount == "" {
		// Pre-pool Codex sessions live in the adopted default CODEX_HOME.
		if adopted := store.AdoptedAccountName(cfg); adopted != "" {
			resumeAccount = adopted
		} else {
			return codex.Exec(ctx, opts)
		}
	}
	h := handoffFor(ctx, delegation)
	pooled := accountpool.PoolOptions{
		Pin:           delegation.Account,
		ResumeAccount: resumeAccount,
		Handoff: accountpool.Handoff{
			JobID:         h.JobID,
			StartRevision: h.StartRevision,
			Task:          h.Task,
		},
	}
	return codex.ExecAccounts(ctx, opts, pooled, codexpool.JobPort{
		Store:    store,
		OnChoose: jobAccountRecorder(ctx, delegation.CWD),
		Probe:    store.ProbeQuotaFor,
	})
}

// handoffFor is what a fresh conversation continuing this job's work is
// told: where the work began, and for a resumed session the task its first
// job was given, read from that job's record when it is still there.
func handoffFor(ctx context.Context, delegation input.Delegation) gemini.Handoff {
	handoff := gemini.Handoff{JobID: executil.JobID(ctx)}
	if handoff.JobID != "" {
		if job, err := jobs.NewStore(delegation.CWD).Load(handoff.JobID); err == nil {
			handoff.StartRevision = job.StartRevision
			if delegation.Resume != "" && job.Origin != nil {
				origin := jobs.NewStore(job.Origin.CWD)
				if task, err := origin.ReadPrompt(job.Origin.ID); err == nil && strings.TrimSpace(task) != "" {
					handoff.Task = task
					if first, err := origin.Load(job.Origin.ID); err == nil && first.StartRevision != "" {
						handoff.StartRevision = first.StartRevision
					}
				}
			}
		}
	}
	if handoff.StartRevision == "" {
		if head, err := exec.Command("git", "-C", delegation.CWD, "rev-parse", "HEAD").Output(); err == nil {
			handoff.StartRevision = strings.TrimSpace(string(head))
		}
	}
	return handoff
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
		err := store.WithJobLockBlocking(id, func() error {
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
		if errors.Is(err, jobs.ErrRecordRemoved) {
			// The job's record went with its worktree; the run goes on.
			return nil
		}
		return err
	}
}

// sessionAccount is the pool account a session lives on: the account it was
// opened on, as its latest job that knows says. A job agy never opened the
// session in (refused, or stopped before) knows nothing and is passed over;
// a session opened on agy's own sign-in has no account.
func sessionAccount(previous []jobs.Job) string {
	var latest *jobs.Job
	for i, job := range previous {
		if job.SessionAccount == "" {
			continue
		}
		if latest == nil || job.CreatedAt.After(latest.CreatedAt) || job.CreatedAt.Equal(latest.CreatedAt) && job.ID > latest.ID {
			latest = &previous[i]
		}
	}
	if latest == nil {
		return ""
	}
	return latest.SessionAccount
}

// checkAccount refuses a launch pinned to an account the target's pool does not have.
func checkAccount(targetAgent, name string) error {
	if name == "" {
		return nil
	}
	if targetAgent == string(agent.CodexID) {
		store, err := codexpool.Open()
		if err != nil {
			return err
		}
		store = store.ForLaunch(context.Background())
		_, _ = store.EnsureAdopted()
		cfg, _, err := store.Load()
		if err != nil {
			return err
		}
		if !cfg.Has(name) {
			if len(cfg.Accounts) == 0 {
				return errors.New("--account " + name + ": the Codex account pool has no accounts; add one with `peeragent codex-pool add NAME`")
			}
			return fmt.Errorf("--account %s: the Codex account pool has no account by that name; `peeragent codex-pool status` lists them", name)
		}
		return nil
	}
	store, err := agypool.Open()
	if err != nil {
		return err
	}
	cfg, _, err := store.ForLaunch(context.Background()).Load()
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

// originOf is the job that began a session's work: the session's first job,
// or the job it in turn names. Its prompt is the task a conversation
// continuing the session elsewhere is given.
func originOf(previous []jobs.Job) *jobs.JobRef {
	var first *jobs.Job
	for i, job := range previous {
		if first == nil || job.CreatedAt.Before(first.CreatedAt) || job.CreatedAt.Equal(first.CreatedAt) && job.ID < first.ID {
			first = &previous[i]
		}
	}
	switch {
	case first == nil:
		return nil
	case first.Origin != nil:
		return first.Origin
	}
	return &jobs.JobRef{ID: first.ID, CWD: first.CWD}
}
