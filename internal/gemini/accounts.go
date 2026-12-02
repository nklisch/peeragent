package gemini

import (
	"context"
	"slices"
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
var AccountEnv = []string{"SSH_CONNECTION=127.0.0.1 0 127.0.0.1 0"}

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

// continuationNote follows the task when a job moves to another account
// after work began, or leaves the account its resumed session lives on: the
// new conversation has none of the earlier one's history, only its work.
const continuationNote = "Note from peeragent: an earlier conversation on another Antigravity account started this task " +
	"and stopped before it finished, because that account ran out of quota or could not continue. " +
	"Its work, if any, is in this working tree. Read `git status` and `git diff` first, " +
	"then carry on from where it stopped and finish the task."

// PoolOptions are what a pooled job adds to its Options.
type PoolOptions struct {
	// Pin runs the job on this account and no other, automatic or not.
	Pin string
	// ResumeAccount is the account the resumed session lives on.
	ResumeAccount string
}

// ResetNamed reports whether a quota stop's own words named its reset, as
// against the hold peeragent assumes when agy names none.
func ResetNamed(outcome Outcome) bool {
	if outcome.Kind != KindQuota {
		return false
	}
	_, named := resetAt(outcome.Message, time.Now())
	return named
}

// ContinuationPrompt is the prompt a job continues with on another account.
func ContinuationPrompt(prompt string) string { return prompt + "\n\n" + continuationNote }

// ExecAccounts runs the job on the pool's accounts: each attempt on the
// account the pool chooses, moving on when an account's quota, sign-in or
// capacity stops it, until an attempt ends otherwise or the pool refuses.
// Each account is tried at most once a job.
func ExecAccounts(ctx context.Context, opts Options, pooled PoolOptions, pool Accounts) (Result, error) {
	run := &pooledRun{opts: opts, prompt: opts.Prompt, resume: opts.Resume, prefer: pooled.ResumeAccount}
	for {
		if err := ctx.Err(); err != nil {
			return run.finish(Result{ExitCode: 1, Interrupted: true, FailureMessage: err.Error()}), err
		}
		account, refusal, err := pool.Next(ctx, Ask{Job: executil.JobID(ctx), Model: opts.Model, Tried: run.tried, Prefer: run.prefer, Only: pooled.Pin})
		if err != nil {
			return run.finish(Result{ExitCode: 1, FailureMessage: "account pool: " + err.Error()}), err
		}
		if refusal != nil {
			return run.refused(*refusal), nil
		}
		run.account = account.Name
		result, moveOn, err := run.attempt(ctx, pool, account)
		if err != nil || !moveOn {
			return run.finish(result), err
		}
	}
}

type pooledRun struct {
	opts     Options
	prompt   string
	resume   string
	prefer   string
	tried    []string
	records  []executil.AccountAttempt
	account  string
	last     *Attempt
	warnings []string
}

// attempt runs on one account: once, and once more in a fresh conversation
// when the saved one can no longer be sent. moveOn says the job continues on
// another account.
func (r *pooledRun) attempt(ctx context.Context, pool Accounts, account Account) (Result, bool, error) {
	opts := r.opts
	opts.GeminiDir, opts.AppDataDir = account.GeminiDir, AppDataDir
	opts.Env = append(slices.Clone(r.opts.Env), AccountEnv...)
	opts.Prompt, opts.Resume = r.prompt, ""
	if r.resume != "" {
		if account.Name == r.prefer {
			opts.Resume = r.resume
		} else {
			// The session lives on an account with no room: its work goes on
			// in a fresh conversation here.
			opts.Prompt = ContinuationPrompt(r.opts.Prompt)
		}
	}
	retried := false
	for {
		started := time.Now().UTC()
		attempt, result, err := RunAttempt(ctx, opts)
		r.last = &attempt
		if recordErr := pool.Record(ctx, account.Name, r.opts.Model, attempt); recordErr != nil {
			r.warnings = append(r.warnings, "account pool: "+recordErr.Error())
		}
		r.records = append(r.records, executil.AccountAttempt{
			Account: account.Name, AgentSession: attempt.Session, Outcome: string(attempt.Outcome.Kind),
			Message: attempt.Outcome.Message, BeforeWork: attempt.BeforeWork, ResetsAt: attempt.Outcome.ResetsAt,
			StartedAt: started, FinishedAt: time.Now().UTC(),
		})
		if err != nil {
			return result, false, err
		}
		resumed := opts.Resume != ""
		switch attempt.Outcome.Kind {
		case KindBrokenConversation:
			if retried {
				return result, false, nil
			}
			retried = true
			if resumed || !attempt.BeforeWork {
				opts.Prompt = ContinuationPrompt(r.opts.Prompt)
			}
			opts.Resume = ""
			continue
		case KindQuota, KindSignIn, KindVerification, KindBusy:
			r.tried = append(r.tried, account.Name)
			r.prefer, r.resume = "", ""
			// Once work began, or a conversation was left, the work is
			// in the tree and every later account continues it.
			if resumed || !attempt.BeforeWork || opts.Prompt != r.opts.Prompt {
				r.prompt = ContinuationPrompt(r.opts.Prompt)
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
		if !refusal.ResetsAt.IsZero() {
			result.UsageResetsIn = max(time.Until(refusal.ResetsAt), time.Second)
		}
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
	result.Attempts = r.records
	for _, warning := range r.warnings {
		result.Stderr = joinText(result.Stderr, "peeragent: "+warning)
	}
	return result
}
