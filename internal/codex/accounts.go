package codex

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nklisch/peeragent/internal/accountpool"
	"github.com/nklisch/peeragent/internal/executil"
)

// AccountEnvRemoved are dropped from codex's environment on a pool account so
// an ambient API key does not bypass the account's own sign-in.
var AccountEnvRemoved = []string{"CODEX_API_KEY"}

// Accounts is the Codex account pool as one job's attempts see it.
type Accounts interface {
	Next(ctx context.Context, ask accountpool.Ask) (accountpool.AccountTarget, *accountpool.Refusal, error)
	Record(ctx context.Context, account, model string, outcome accountpool.Outcome) error
}

// ExecAccounts runs a Codex job on the pool's accounts, handing on to the next
// enabled account when an account hits a usage limit or needs sign-in. Each
// account is tried at most once per job.
func ExecAccounts(ctx context.Context, opts Options, pooled accountpool.PoolOptions, pool Accounts) (Result, error) {
	return execAccountsWith(ctx, opts, pooled, pool, Exec)
}

func execAccountsWith(
	ctx context.Context,
	opts Options,
	pooled accountpool.PoolOptions,
	pool Accounts,
	runFn func(context.Context, Options) (Result, error),
) (Result, error) {
	run := &pooledRun{
		opts:    opts,
		prompt:  opts.Prompt,
		resume:  opts.Resume,
		prefer:  pooled.ResumeAccount,
		handoff: pooled.Handoff,
		runFn:   runFn,
	}
	only := pooled.Pin
	if opts.Resume != "" && pooled.Handoff.Task == "" && only == "" {
		only, run.held = pooled.ResumeAccount, true
	}
	for {
		if err := ctx.Err(); err != nil {
			return run.finish(Result{ExitCode: 1, Interrupted: true, FailureMessage: err.Error()}), err
		}
		account, refusal, err := pool.Next(ctx, accountpool.Ask{
			Job:    executil.JobID(ctx),
			Model:  opts.Model,
			Tried:  run.tried,
			Prefer: run.prefer,
			Only:   only,
		})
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
		res, moveOn, err := run.attempt(ctx, pool, account)
		if err != nil || !moveOn {
			return run.finish(res), err
		}
	}
}

type pooledRun struct {
	opts      Options
	handoff   accountpool.Handoff
	prompt    string
	resume    string
	prefer    string
	held      bool
	tried     []string
	records   []executil.AccountAttempt
	account   string
	last      *attemptRecord
	warnings  []string
	lastWords string
	opened    struct{ session, account string }
	runFn     func(context.Context, Options) (Result, error)
}

type attemptRecord struct {
	session     string
	logPath     string
	turnStarted bool
	message     string
	beforeWork  bool
	outcome     accountpool.Outcome
}

func (r *pooledRun) attempt(ctx context.Context, pool Accounts, account accountpool.AccountTarget) (Result, bool, error) {
	opts := r.opts
	opts.Env = append(slices.Clone(r.opts.Env), "CODEX_HOME="+account.Dir)
	opts.EnvRemoved = append(slices.Clone(r.opts.EnvRemoved), AccountEnvRemoved...)
	opts.Prompt, opts.Resume = r.prompt, ""
	if r.resume != "" {
		if account.Name == r.prefer {
			opts.Resume = r.resume
		} else {
			opts.Prompt = accountpool.ContinuationPrompt("Codex", r.handoff, r.lastWords, r.opts.Prompt, false)
		}
	}

	attemptCtx := executil.WithProgress(ctx, func(progress executil.Progress) error {
		if progress.AgentSession != "" {
			progress.Account = account.Name
		}
		return executil.ReportProgress(ctx, progress)
	})

	started := time.Now().UTC()
	res, err := r.runFn(attemptCtx, opts)
	now := time.Now().UTC()
	beforeWork := !didWork(res)
	outcome := classifyAttempt(res, err, now)

	rec := attemptRecord{
		session:     res.AgentSession,
		logPath:     res.AgentLogPath,
		turnStarted: res.TurnStarted,
		message:     res.FinalMessage,
		beforeWork:  beforeWork,
		outcome:     outcome,
	}
	if rec.message == "" {
		rec.message = res.Stdout
	}
	r.last = &rec
	if res.AgentSession != "" {
		r.opened.session, r.opened.account = res.AgentSession, account.Name
	}
	if recordErr := pool.Record(ctx, account.Name, r.opts.Model, outcome); recordErr != nil {
		r.warnings = append(r.warnings, "account pool: "+recordErr.Error())
	}
	r.records = append(r.records, executil.AccountAttempt{
		Account:      account.Name,
		AgentSession: res.AgentSession,
		Outcome:      string(outcome.Kind),
		Message:      outcome.Message,
		BeforeWork:   beforeWork,
		StartedAt:    started,
		FinishedAt:   now,
	})
	if err != nil {
		return res, false, err
	}
	resumed := opts.Resume != ""
	if strings.TrimSpace(rec.message) != "" {
		r.lastWords = rec.message
	}
	switch outcome.Kind {
	case accountpool.KindQuota, accountpool.KindSignIn:
		r.tried = append(r.tried, account.Name)
		r.prefer, r.resume = "", ""
		if resumed || !beforeWork || opts.Prompt != r.opts.Prompt {
			r.prompt = accountpool.ContinuationPrompt("Codex", r.handoff, r.lastWords, r.opts.Prompt, false)
		}
		return res, true, nil
	default:
		return res, false, nil
	}
}

// didWork says the run did something a second run would repeat. Codex names its
// actions by item type and adds new ones, so everything counts but the turn's
// own bookkeeping, what the model thought, and its words (FinalMessage).
func didWork(res Result) bool {
	if strings.TrimSpace(res.FinalMessage) != "" {
		return true
	}
	for _, line := range strings.Split(res.RawStdout, "\n") {
		var event struct {
			Type string `json:"type"`
			Item struct {
				Type string `json:"type"`
			} `json:"item"`
		}
		if json.Unmarshal([]byte(line), &event) != nil || event.Type == "" {
			continue
		}
		switch event.Type {
		case "thread.started", "turn.started", "turn.failed", "error":
			continue
		}
		if strings.HasPrefix(event.Type, "item.") {
			switch event.Item.Type {
			case "", "agent_message", "reasoning", "user_message", "error":
				continue
			}
		}
		return true
	}
	return false
}

func classifyAttempt(res Result, err error, now time.Time) accountpool.Outcome {
	switch {
	case err != nil:
		return accountpool.Outcome{Kind: accountpool.KindFailed, Message: err.Error()}
	case res.UsageLimited:
		out := accountpool.Outcome{
			Kind:       accountpool.KindQuota,
			Message:    res.FailureMessage,
			QuotaGroup: "codex",
			ResetsAt:   now.Add(time.Hour),
			ResetFrom:  accountpool.ResetFromDefault,
		}
		if at, ok := ParseUsageReset(res.FailureMessage, now); ok {
			out.ResetsAt = at
			out.ResetFrom = accountpool.ResetFromStop
		}
		return out
	case res.AuthRequired:
		return accountpool.Outcome{Kind: accountpool.KindSignIn, Message: res.FailureMessage}
	case res.OutputLimit:
		return accountpool.Outcome{Kind: accountpool.KindOutputLimit, Message: res.FailureMessage}
	case res.Interrupted:
		return accountpool.Outcome{Kind: accountpool.KindInterrupted, Message: res.FailureMessage}
	case res.CapacityExhausted:
		// Model capacity is global rather than per-account; leave Codex's
		// existing --retry-capacity flow to resume this session.
		return accountpool.Outcome{Kind: accountpool.KindFailed, Message: res.FailureMessage}
	case res.ExitCode == 0 && res.Failure == "":
		return accountpool.Outcome{Kind: accountpool.KindSuccess}
	default:
		return accountpool.Outcome{Kind: accountpool.KindFailed, Message: res.FailureMessage}
	}
}

func (r *pooledRun) refused(refusal accountpool.Refusal) Result {
	res := Result{ExitCode: 1, FailureMessage: refusal.Message, UsageScope: refusal.Scope}
	if r.last != nil {
		res.AgentSession = r.last.session
		res.AgentLogPath = r.last.logPath
		res.TurnStarted = r.last.turnStarted
		res.Stdout = r.last.message
	}
	switch refusal.Kind {
	case accountpool.KindQuota:
		res.UsageLimited = true
		res.UsageResetsAt = refusal.ResetsAt
	case accountpool.KindSignIn, accountpool.KindVerification:
		res.AuthRequired = true
	case accountpool.KindBusy:
		res.CapacityExhausted = true
	}
	return r.finish(res)
}

func (r *pooledRun) finish(res Result) Result {
	if res.Account == "" {
		res.Account = r.account
	}
	if r.opened.session != "" && (res.AgentSession == "" || res.AgentSession == r.opened.session) {
		res.AgentSession, res.SessionAccount = r.opened.session, r.opened.account
	}
	res.Attempts = r.records
	for _, warning := range r.warnings {
		if res.Stderr == "" {
			res.Stderr = "peeragent: " + warning
		} else {
			res.Stderr += "\npeeragent: " + warning
		}
	}
	return res
}

var (
	usageAtDatePattern = regexp.MustCompile(`(?i)try again at ([A-Za-z]+)\s+(\d{1,2})(?:st|nd|rd|th)?,\s*(\d{4})\s+(\d{1,2}:\d{2}\s*[AP]M)`)
	usageAtTimePattern = regexp.MustCompile(`(?i)try again at (\d{1,2}:\d{2}\s*[AP]M)`)
	usageInPattern     = regexp.MustCompile(`(?i)try again in\s+([0-9a-z\s]+?)(?:\.|$)`)
	usageDurationPart  = regexp.MustCompile(`(?i)(\d+)\s*(days?|d|hours?|hrs?|h|minutes?|mins?|m|seconds?|secs?|s)\b`)
)

// ParseUsageReset extracts a reset instant from Codex's usage-limit message
// (e.g. "try again at Nov 3rd, 2026 11:48 PM" or "try again in 2 hours 15 minutes").
func ParseUsageReset(message string, now time.Time) (time.Time, bool) {
	if m := usageAtDatePattern.FindStringSubmatch(message); m != nil {
		cleaned := fmt.Sprintf("%s %s, %s %s", m[1], m[2], m[3], strings.ToUpper(strings.Join(strings.Fields(m[4]), " ")))
		for _, layout := range []string{"Jan 2, 2006 3:04 PM", "January 2, 2006 3:04 PM"} {
			if parsed, err := time.ParseInLocation(layout, cleaned, now.Location()); err == nil {
				return parsed.UTC(), true
			}
		}
	}
	if m := usageAtTimePattern.FindStringSubmatch(message); m != nil {
		cleaned := strings.ToUpper(strings.Join(strings.Fields(m[1]), " "))
		if t, err := time.ParseInLocation("3:04 PM", cleaned, now.Location()); err == nil {
			local := now.In(now.Location())
			candidate := time.Date(local.Year(), local.Month(), local.Day(), t.Hour(), t.Minute(), 0, 0, now.Location())
			if !candidate.After(now) {
				candidate = candidate.Add(24 * time.Hour)
			}
			return candidate.UTC(), true
		}
	}
	if m := usageInPattern.FindStringSubmatch(message); m != nil {
		var total time.Duration
		for _, part := range usageDurationPart.FindAllStringSubmatch(m[1], -1) {
			n, err := strconv.Atoi(part[1])
			if err != nil {
				continue
			}
			switch strings.ToLower(part[2]) {
			case "d", "day", "days":
				total += time.Duration(n) * 24 * time.Hour
			case "h", "hr", "hrs", "hour", "hours":
				total += time.Duration(n) * time.Hour
			case "m", "min", "mins", "minute", "minutes":
				total += time.Duration(n) * time.Minute
			case "s", "sec", "secs", "second", "seconds":
				total += time.Duration(n) * time.Second
			}
		}
		if total > 0 {
			return now.Add(total).UTC(), true
		}
	}
	return time.Time{}, false
}
