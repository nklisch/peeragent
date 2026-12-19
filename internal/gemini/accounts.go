package gemini

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/nklisch/peeragent/internal/executil"
)

// AppDataDir is the folder beneath an account's gemini dir where agy keeps
// that account's sign-in and conversations. agy joins it beneath the gemini
// dir even when it is absolute.
const AppDataDir = "antigravity-acp"

// AccountEnv is added to every agy start on a pool account. On agy 1.5.21 a
// Google sign-in is kept in the account's folder only when agy believes it
// runs over SSH; otherwise it uses the one OS keyring entry, the desktop's
// account, whatever --gemini-dir says, and nothing reports the difference.
var AccountEnv = []string{"SSH_CONNECTION=127.0.0.1 0 127.0.0.1 0", "AGY_CLI_DISABLE_AUTO_UPDATE=true"}

// AccountEnvRemoved are dropped from agy's environment on a pool account: an
// API key or service credential there would take precedence over the
// account's Google sign-in, and the job would not run on the account at all.
var AccountEnvRemoved = []string{"GEMINI_API_KEY", "GOOGLE_API_KEY", "GOOGLE_APPLICATION_CREDENTIALS"}

// Usage scopes of a stop the pool decided.
const (
	ScopePool    = "pool"
	ScopeAccount = "account"
)

// Account is a pool account an attempt runs on.
type Account struct {
	Name      string
	GeminiDir string
}

// Ask is what a job's next attempt needs from the pool.
type Ask struct {
	Job   string
	Model string
	// Tried are the accounts this job has tried already, in order.
	Tried []string
	// Prefer is taken first while it is a candidate: the account the resumed
	// session lives on.
	Prefer string
	// Only pins the job to one account, automatic or not.
	Only string
}

// Refusal says why no account can take the attempt; it ends the job.
type Refusal struct {
	// Kind is KindQuota, KindSignIn, KindBusy or KindFailed.
	Kind    Kind
	Message string
	// ResetsAt is when the first account takes the model again; zero when
	// nothing names a time.
	ResetsAt time.Time
	Scope    string
}

// Accounts is the account pool as one job's attempts see it.
type Accounts interface {
	// Next chooses the account for the job's next attempt, or refuses.
	Next(ctx context.Context, ask Ask) (Account, *Refusal, error)
	// Record tells the pool how an attempt on account ended.
	Record(ctx context.Context, account, model string, attempt Attempt) error
}

// QuotaWatcher is a pool that reads an account's quota from the agy an
// attempt runs on, while it runs and as it ends.
type QuotaWatcher interface {
	WatchQuota(ctx context.Context, account string, read ReadUsage) (done func(final bool))
}

// PoolOptions are what a pooled job adds to its Options.
type PoolOptions struct {
	// Pin runs the job on this account and no other, automatic or not.
	Pin string
	// ResumeAccount is the account the resumed session lives on.
	ResumeAccount string
	// Handoff is what a fresh conversation continuing the job's work is told.
	Handoff Handoff
}

// Handoff is what a fresh conversation continuing a job's work is told, so
// work already done stays done.
type Handoff struct {
	// JobID is the job, whose messages hold earlier questions and answers.
	JobID string
	// StartRevision is HEAD when the work began: the job's launch, or for a
	// resumed session its first job's. Empty outside Git.
	StartRevision string
	// Task is a resumed session's original task; empty for a fresh job, whose
	// prompt is its task. A resumed session whose task is unknown is never
	// continued in a fresh conversation: its prompt may be only "continue".
	Task string
}

// lastWordsShown bounds the earlier conversation's last words a hand-off
// quotes.
const lastWordsShown = 1500

// continuation is the prompt a fresh conversation continues the work with:
// first what it must check before repeating anything, then the task. sameAccount
// says the saved conversation could no longer be sent, as against an account
// running out.
func (r *pooledRun) continuation(sameAccount bool) string {
	var b strings.Builder
	where, why := "on another Antigravity account", "that account ran out of quota or could not continue"
	if sameAccount {
		where, why = "on this account", "its saved conversation could no longer be sent to the model"
	}
	fmt.Fprintf(&b, "Note from peeragent, read before anything else: this task goes on in a fresh conversation. "+
		"An earlier conversation %s worked on it and stopped before it finished, because %s. "+
		"You do not have its history, and some of the task may already be done.\n\nBefore you change anything:\n", where, why)
	if rev := r.handoff.StartRevision; rev != "" {
		fmt.Fprintf(&b, "- Find what is already done. The work began at revision %s: `git log --oneline %s..HEAD` shows what was committed since; "+
			"`git status`, `git diff --staged` and `git diff` show what is staged, changed and new.\n", rev, rev)
	} else {
		b.WriteString("- Find what is already done: in Git, `git log`, `git status`, `git diff --staged` and `git diff`; otherwise the files the task names.\n")
	}
	b.WriteString("- Where the task acts outside this working tree (files written elsewhere, commands with lasting effects, messages sent), " +
		"check whether each step already happened before doing it again.\n" +
		"- Do not redo or overwrite finished work: carry on from where it stopped.\n")
	if r.handoff.JobID != "" {
		fmt.Fprintf(&b, "- Earlier questions and answers for this job: `peeragent messages %s`.\n", r.handoff.JobID)
	}
	if words := strings.TrimSpace(r.lastWords); words != "" {
		if runes := []rune(words); len(runes) > lastWordsShown {
			words = "…" + string(runes[len(runes)-lastWordsShown:])
		}
		fmt.Fprintf(&b, "\nThe earlier conversation's last words:\n%s\n", words)
	}
	if r.handoff.Task != "" {
		fmt.Fprintf(&b, "\nThe task the earlier conversation was working on:\n%s\n\nIts latest instruction follows.\n", strings.TrimSpace(r.handoff.Task))
	}
	b.WriteString("\n")
	b.WriteString(r.opts.Prompt)
	return b.String()
}

// ExecAccounts runs the job on the pool's accounts: each attempt on the
// account the pool chooses, moving on when an account's quota, sign-in or
// capacity stops it, until an attempt ends otherwise or the pool refuses.
// Each account is tried at most once a job.
func ExecAccounts(ctx context.Context, opts Options, pooled PoolOptions, pool Accounts) (Result, error) {
	run := &pooledRun{opts: opts, prompt: opts.Prompt, resume: opts.Resume, prefer: pooled.ResumeAccount, handoff: pooled.Handoff}
	only := pooled.Pin
	if opts.Resume != "" && pooled.Handoff.Task == "" && only == "" {
		// Without its task the session cannot go on elsewhere: it waits for
		// its own account.
		only, run.held = pooled.ResumeAccount, true
	}
	for {
		if err := ctx.Err(); err != nil {
			return run.finish(Result{ExitCode: 1, Interrupted: true, FailureMessage: err.Error()}), err
		}
		account, refusal, err := pool.Next(ctx, Ask{Job: executil.JobID(ctx), Model: opts.Model, Tried: run.tried, Prefer: run.prefer, Only: only})
		if err != nil {
			return run.finish(Result{ExitCode: 1, FailureMessage: "account pool: " + err.Error()}), err
		}
		if refusal != nil {
			executil.RecordPoolReturn(run.records, refusal.ResetsAt)
			if run.held {
				refusal.Message = fmt.Sprintf("session %s lives on account %s, and this job does not have the task it began with, "+
					"so it was not continued in a fresh conversation on another account: %s. Resume it once %s has room, or start a new job with the whole task",
					opts.Resume, pooled.ResumeAccount, refusal.Message, pooled.ResumeAccount)
			}
			return run.refused(*refusal), nil
		}
		executil.RecordPoolReturn(run.records, time.Time{})
		run.account = account.Name
		result, moveOn, err := run.attempt(ctx, pool, account)
		if err != nil || !moveOn {
			return run.finish(result), err
		}
	}
}

type pooledRun struct {
	opts     Options
	handoff  Handoff
	prompt   string
	resume   string
	prefer   string
	held     bool
	tried    []string
	records  []executil.AccountAttempt
	account  string
	last     *Attempt
	warnings []string
	// lastWords are the last words of the conversation the work moved from.
	lastWords string
	// opened is the latest session an attempt opened, and its account.
	opened struct{ session, account string }
}

// attempt runs on one account: once, and once more in a fresh conversation
// when the saved one can no longer be sent. moveOn says the job continues on
// another account.
func (r *pooledRun) attempt(ctx context.Context, pool Accounts, account Account) (Result, bool, error) {
	opts := r.opts
	opts.GeminiDir, opts.AppDataDir = account.GeminiDir, AppDataDir
	opts.Env = append(slices.Clone(r.opts.Env), AccountEnv...)
	opts.EnvRemoved = AccountEnvRemoved
	if watcher, ok := pool.(QuotaWatcher); ok {
		opts.Watch = func(read ReadUsage) func(bool) { return watcher.WatchQuota(ctx, account.Name, read) }
	}
	opts.Prompt, opts.Resume = r.prompt, ""
	if r.resume != "" {
		if account.Name == r.prefer {
			opts.Resume = r.resume
		} else {
			// The session lives on an account with no room: its work goes on
			// in a fresh conversation here.
			opts.Prompt = r.continuation(false)
		}
	}
	// What the session events say is paired with this account.
	attemptCtx := executil.WithProgress(ctx, func(progress executil.Progress) error {
		if progress.AgentSession != "" {
			progress.Account = account.Name
		}
		return executil.ReportProgress(ctx, progress)
	})
	retried := false
	for {
		started := time.Now().UTC()
		attempt, result, err := RunAttempt(attemptCtx, opts)
		r.last = &attempt
		if attempt.Session != "" {
			r.opened.session, r.opened.account = attempt.Session, account.Name
		}
		if recordErr := pool.Record(ctx, account.Name, r.opts.Model, attempt); recordErr != nil {
			r.warnings = append(r.warnings, "account pool: "+recordErr.Error())
		}
		r.records = append(r.records, executil.AccountAttempt{
			Account: account.Name, AgentSession: attempt.Session, Outcome: string(attempt.Outcome.Kind),
			Message: attempt.Outcome.Message, BeforeWork: attempt.BeforeWork,
			StartedAt: started, FinishedAt: time.Now().UTC(),
		})
		if err != nil {
			return result, false, err
		}
		resumed := opts.Resume != ""
		if strings.TrimSpace(attempt.Message) != "" {
			r.lastWords = attempt.Message
		}
		switch attempt.Outcome.Kind {
		case KindBrokenConversation:
			if retried || resumed && r.handoff.Task == "" {
				// A resumed session without its task cannot start over blind.
				return result, false, nil
			}
			retried = true
			if resumed || !attempt.BeforeWork {
				opts.Prompt = r.continuation(true)
			}
			opts.Resume = ""
			continue
		case KindQuota, KindSignIn, KindVerification, KindBusy:
			r.tried = append(r.tried, account.Name)
			r.prefer, r.resume = "", ""
			// Once work began, or a conversation was left, the work is
			// in the tree and every later account continues it.
			if resumed || !attempt.BeforeWork || opts.Prompt != r.opts.Prompt {
				r.prompt = r.continuation(false)
			}
			return result, true, nil
		default:
			return result, false, nil
		}
	}
}

// refused ends the job with the pool's reason, keeping what the last attempt
// left: its session can be resumed once its account has room.
func (r *pooledRun) refused(refusal Refusal) Result {
	result := Result{ExitCode: 1, FailureMessage: refusal.Message, UsageScope: refusal.Scope}
	if r.last != nil {
		result.AgentSession = r.last.Session
		result.AgentLogPath = r.last.LogPath
		result.TurnStarted = r.last.TurnStarted
		result.Stdout = r.last.Message
	}
	switch refusal.Kind {
	case KindQuota:
		result.UsageLimited = true
		result.UsageResetsAt = refusal.ResetsAt
	case KindSignIn, KindVerification:
		result.AuthRequired = true
	case KindBusy:
		result.CapacityExhausted = true
	}
	return r.finish(result)
}

func (r *pooledRun) finish(result Result) Result {
	if result.Account == "" {
		result.Account = r.account
	}
	// The job's session is the latest one an attempt opened, with its account.
	if r.opened.session != "" && (result.AgentSession == "" || result.AgentSession == r.opened.session) {
		result.AgentSession, result.SessionAccount = r.opened.session, r.opened.account
	}
	result.Attempts = r.records
	for _, warning := range r.warnings {
		result.Stderr = joinText(result.Stderr, "peeragent: "+warning)
	}
	return result
}
