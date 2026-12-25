package app

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"strings"
	"time"

	"github.com/nklisch/peeragent/internal/agent"
	"github.com/nklisch/peeragent/internal/claude"
	"github.com/nklisch/peeragent/internal/codex"
	"github.com/nklisch/peeragent/internal/executil"
	"github.com/nklisch/peeragent/internal/gemini"
	"github.com/nklisch/peeragent/internal/input"
	"github.com/nklisch/peeragent/internal/jobs"
	"github.com/nklisch/peeragent/internal/prompt"
	"github.com/nklisch/peeragent/internal/result"
	"github.com/nklisch/peeragent/internal/zai"
)

type targetExecutor struct{}

func (targetExecutor) Execute(ctx context.Context, delegation input.Delegation) (execution executil.Result, err error) {
	machineCfg, cfgErr := executil.LoadMachineConfig()
	if cfgErr != nil {
		return executil.Result{
			ExitCode:       2,
			FailureMessage: cfgErr.Error(),
		}, cfgErr
	}
	ctx = executil.WithPathPrepend(ctx, machineCfg.PathPrepend)
	jobID := executil.JobID(ctx)
	guardOpts := executil.MemoryGuardOptions{
		JobID:        jobID,
		OnScopeStart: jobScopeRecorder(jobID, delegation.CWD),
		OnOOMKill:    jobOOMInboxNotifier(jobID, delegation.CWD),
	}
	ctx, finish, guardErr := executil.WithMemoryGuard(ctx, guardOpts)
	if guardErr != nil {
		if errors.Is(guardErr, executil.ErrScopeUnavailable) {
			return executil.Result{
				ExitCode:       1,
				Failure:        executil.FailureScopeUnavailable,
				FailureMessage: guardErr.Error(),
				MemoryGuard:    "unavailable: " + guardErr.Error(),
			}, guardErr
		}
		return executil.Result{
			ExitCode:       2,
			FailureMessage: guardErr.Error(),
		}, guardErr
	}
	defer finish(&execution)
	targetID := agent.ID(delegation.Agent)
	if targetID == "" {
		targetID = agent.DefaultID()
	}
	definition, ok := agent.Lookup(targetID)
	if !ok {
		return executil.Result{ExitCode: 2}, fmt.Errorf("unsupported delegation agent %q", delegation.Agent)
	}
	agentPrompt := prompt.BuildWithOptions(definition.PromptIdentity, delegation.TaskText, delegation.NoPreamble)
	switch definition.ID {
	case agent.GeminiID:
		return execGemini(ctx, delegation, gemini.Options{
			CWD:             delegation.CWD,
			Prompt:          agentPrompt,
			FullAccess:      delegation.FullAccess,
			KeepTerminalEnv: delegation.KeepTerminalEnv,
			Effort:          delegation.Effort,
			Model:           delegation.Model,
			Resume:          delegation.Resume,
		})
	case agent.ClaudeID:
		return claude.Exec(ctx, claude.Options{
			CWD:             delegation.CWD,
			Prompt:          agentPrompt,
			FullAccess:      delegation.FullAccess,
			KeepTerminalEnv: delegation.KeepTerminalEnv,
			Effort:          delegation.Effort,
			Model:           delegation.Model,
			Resume:          delegation.Resume,
		})
	case agent.ZAIID:
		return zai.Exec(ctx, zai.Options{
			CWD:             delegation.CWD,
			Prompt:          agentPrompt,
			FullAccess:      delegation.FullAccess,
			KeepTerminalEnv: delegation.KeepTerminalEnv,
			Effort:          delegation.Effort,
			Model:           delegation.Model,
			Resume:          delegation.Resume,
		})
	case agent.CodexID:
		return execCodex(ctx, delegation, codex.Options{
			CWD:             delegation.CWD,
			Prompt:          agentPrompt,
			FullAccess:      delegation.FullAccess,
			KeepTerminalEnv: delegation.KeepTerminalEnv,
			Profile:         delegation.Profile,
			Effort:          delegation.Effort,
			Model:           delegation.Model,
			Resume:          delegation.Resume,
		})
	default:
		return executil.Result{ExitCode: 2}, fmt.Errorf("unsupported delegation agent %q", delegation.Agent)
	}
}

// ResultFromExecution preserves the CLI's established result semantics while
// keeping target-specific execution behind the application port.
func ResultFromExecution(delegation input.Delegation, execResult executil.Result, execErr error) result.Result {
	status := result.StatusSuccess
	summary := fmt.Sprintf("%s implementation completed", agentDisplayName(delegation))
	if execErr != nil {
		status = result.StatusFailed
		summary = execErr.Error()
	} else if execResult.ExitCode != 0 {
		status = result.StatusFailed
		summary = fmt.Sprintf("%s exited with non-zero status %d", agentDisplayName(delegation), execResult.ExitCode)
		// agy's exit status says nothing of a turn that failed; the runner's
		// verdict does. Pool refusals also carry their own message.
		if (delegation.Agent == string(agent.GeminiID) || execResult.UsageScope != "") && execResult.FailureMessage != "" {
			summary = execResult.FailureMessage
		}
	}

	if status == result.StatusSuccess && strings.TrimSpace(execResult.Stdout) != "" {
		summary = messageSummary(execResult.Stdout)
	}

	if execResult.CapacityExhausted {
		status = result.StatusCapacity
		summary = result.CapacitySummary(delegation.Agent, agentSession(delegation, execResult))
		if execResult.UsageScope != "" {
			// The account pool's own words name the accounts and what to run.
			summary = "stopped: " + string(status) + "; " + execResult.FailureMessage
		}
		if execResult.ExitCode == 0 {
			execResult.ExitCode = 1
		}
	}
	if execResult.OutputLimit {
		status = result.StatusOutputLimit
		summary = result.OutputLimitSummary(delegation.Agent, agentSession(delegation, execResult))
		if execResult.ExitCode == 0 {
			execResult.ExitCode = 1
		}
	}
	if execResult.AuthRequired || execResult.Interrupted {
		status = result.StatusInterrupted
		if execResult.AuthRequired {
			status = result.StatusAuthRequired
		}
		summary = result.RecoverySummary(delegation.Agent, status, agentSession(delegation, execResult))
		if execResult.UsageScope != "" {
			summary = "stopped: " + string(status) + "; " + execResult.FailureMessage
		}
		if execResult.ExitCode == 0 {
			execResult.ExitCode = 1
		}
	}
	if execResult.Failure != "" {
		status = result.StatusFailed
		summary = execResult.FailureMessage
	}
	var usageResetsAt *time.Time
	if execResult.UsageLimited {
		status = result.StatusUsageLimited
		summary = result.UsageLimitSummary(execResult.FailureMessage)
		at := execResult.UsageResetsAt.UTC()
		if at.IsZero() && execResult.UsageResetsIn > 0 {
			at = time.Now().UTC().Add(execResult.UsageResetsIn)
		}
		if !at.IsZero() {
			// Round once, without adding execution or handoff latency.
			at = at.Add(time.Second - 1).Truncate(time.Second)
			usageResetsAt = &at
			summary += "; resets at " + at.Format(time.RFC3339)
		}
		if execResult.ExitCode == 0 {
			execResult.ExitCode = 1
		}
	}
	failureReason := ""
	if status != result.StatusSuccess {
		failureReason = execResult.FailureMessage
		if failureReason == "" {
			failureReason = summary
		}
	}
	stopReason, stopMessage := "", ""
	if execResult.Failure == "policy_refusal" {
		stopReason, stopMessage = "provider_safety_filter", execResult.FailureMessage
		summary = "Stopped by OpenAI's safety filter. " + stopMessage +
			" Resuming this session is likely to fail the same way; start a fresh session for unrelated steps."
	}
	// Failed and resumable stops keep the last update in details, not as a handback.
	var finalMessage *string
	if execResult.FinalMessage != "" && status == result.StatusSuccess {
		finalMessage = &execResult.FinalMessage
	}
	return result.Result{
		Status:        status,
		Failure:       execResult.Failure,
		FailureReason: failureReason,
		Summary:       summary,
		FinalMessage:  finalMessage,
		ChangedFiles:  []string{},
		Verification:  []result.Verification{},
		Details:       executionDetails(execResult.Stdout, execResult.Stderr),
		Metadata: result.Metadata{
			MemoryGuard:     execResult.MemoryGuard,
			Memory:          execResult.Memory,
			LeftRunning:     execResult.LeftRunning,
			StopReason:      stopReason,
			StopMessage:     stopMessage,
			KeepTerminalEnv: delegation.KeepTerminalEnv,
			CWD:             delegation.CWD,
			Agent:           delegation.Agent,
			Access:          accessMode(delegation),
			Profile:         delegation.Profile,
			Effort:          delegation.Effort,
			Model:           delegation.Model,
			UsageResetsAt:   usageResetsAt,
			AgentSession:    agentSession(delegation, execResult),
			ExitCode:        execResult.ExitCode,
			AgentLogPath:    execResult.AgentLogPath,
			UsageScope:      execResult.UsageScope,
			UsageGroup:      execResult.UsageGroup,
			Account:         execResult.Account,
			SessionAccount:  sessionAccountOf(delegation, execResult),
			Attempts:        execResult.Attempts,
			BeforeWork:      execResult.BeforeWork && status == result.StatusFailed,
			Usage:           execResult.Usage,
		},
	}
}

func executionDetails(stdout string, stderr string) string {
	switch {
	case stdout != "" && stderr != "":
		return "stdout:\n" + stdout + "\n\nstderr:\n" + stderr
	case stdout != "":
		return "stdout:\n" + stdout
	case stderr != "":
		return "stderr:\n" + stderr
	default:
		return ""
	}
}

// sessionAccountOf is the account agentSession lives on.
func sessionAccountOf(delegation input.Delegation, execResult executil.Result) string {
	if execResult.AgentSession != "" {
		return execResult.SessionAccount
	}
	return delegation.ResumeAccount
}

func agentSession(delegation input.Delegation, execResult executil.Result) string {
	if execResult.AgentSession != "" {
		return execResult.AgentSession
	}
	return delegation.Resume
}

func agentPromptName(delegation input.Delegation) string {
	if delegation.Agent == string(agent.GeminiID) && delegation.Model == "claude-opus-5-5" {
		// Antigravity also serves Claude; the preamble names the model that runs.
		return "Claude Opus 5.5 through Antigravity CLI"
	}
	return agentDefinition(delegation.Agent).PromptIdentity
}

func agentDefinition(id string) agent.Definition {
	definition, ok := agent.Lookup(agent.ID(id))
	if ok {
		return definition
	}
	definition, _ = agent.Lookup(agent.DefaultID())
	return definition
}

// Keep summaries compact without splitting a UTF-8 character. Details retain
// the complete final message and diagnostics.
func messageSummary(message string) string {
	text := []rune(strings.TrimSpace(message))
	if len(text) > 600 {
		return string(text[:599]) + "…"
	}
	return string(text)
}

func jobScopeRecorder(jobID, cwd string) func(unit, guard string) error {
	if jobID == "" || jobs.ValidateID(jobID) != nil {
		return nil
	}
	store := jobs.NewStore(cwd)
	return func(unit, guard string) error {
		err := store.WithJobLockBlocking(jobID, func() error {
			job, err := store.Load(jobID)
			if err != nil {
				return err
			}
			if jobs.IsTerminalStatus(job.Status) {
				// Canceled while its agent started: a scope nobody noted
				// would outlive the cancel.
				return fmt.Errorf("job %s has ended (%s); its agent does not start", jobID, job.Status)
			}
			if unit != "" {
				job.Scope = unit
			}
			if guard != "" {
				job.MemoryGuard = guard
			}
			return store.Save(job)
		})
		if errors.Is(err, jobs.ErrRecordRemoved) || errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
}

func jobOOMInboxNotifier(jobID, cwd string) func(unit string, count int) {
	if jobID == "" || jobs.ValidateID(jobID) != nil {
		return nil
	}
	store := jobs.NewStore(cwd)
	return func(_ string, count int) {
		_ = store.WithJobLock(jobID, func() error {
			return store.AppendMessageLocked(jobID, "inbox", jobs.Message{
				Time: time.Now().UTC(),
				From: "peeragent",
				Text: fmt.Sprintf("a process in this job was killed at the peer memory limit (oom_kills=%d); run builds and counts through heavy", count),
			})
		})
	}
}
