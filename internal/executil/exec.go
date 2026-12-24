package executil

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

type Result struct {
	MemoryGuard    string
	Memory         *MemoryStats
	LeftRunning    []string
	AuthRequired   bool
	Interrupted    bool
	Failure        string
	FailureMessage string
	TurnStarted    bool
	// BeforeWork says the attempt ended before the agent ran a tool or wrote
	// a word: the same prompt can be sent to its session again.
	BeforeWork        bool
	OutputLimit       bool
	CapacityExhausted bool
	UsageLimited      bool
	// UsageResetsIn is how long until a usage limit resets, when the target
	// said; zero when unknown.
	UsageResetsIn time.Duration
	// UsageResetsAt preserves the absolute deadline supplied by a pool.
	UsageResetsAt time.Time
	ExitCode      int
	Stdout        string
	Stderr        string
	RawStdout     string
	RawStderr     string
	AgentSession  string
	// FinalMessage is the target's final agent message when the adapter could
	// identify one; empty means the target produced none. Stdout may instead
	// hold raw CLI output when no message was found.
	FinalMessage      string
	CompletionStopped bool
	// AgentLogPath is the target's own log for this attempt, when the
	// adapter asked the target to write one into the job folder.
	AgentLogPath string
	// Account is the pool account that served the job's last attempt;
	// Attempts lists every attempt across the pool's accounts.
	Account  string
	Attempts []AccountAttempt
	// SessionAccount is the pool account AgentSession lives on; empty for
	// agy's own sign-in. Account is the one that ran the last attempt.
	SessionAccount string
	// UsageScope is set on a stop the account pool decided: "pool" when no
	// account in the pool has room, "account" for a job pinned to one.
	UsageScope string
	// UsageGroup identifies the shared or model-specific quota that stopped work.
	UsageGroup string
	// Usage is the token usage reported by the target for this attempt, when
	// the target's result envelope includes it.
	Usage *TokenUsage
}

// TokenUsage is the token count a target reported for an attempt.
type TokenUsage struct {
	InputTokens              int64 `json:"input_tokens"`
	CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
	OutputTokens             int64 `json:"output_tokens"`
}

type Runner interface {
	Run(ctx context.Context, name string, args []string, cwd string, stdin string) (Result, error)
}

type OSRunner struct {
	KeepTerminalEnv bool
	Env             []string
	EnvRemoved      []string
	// ObserveStdout receives complete lines, without a scanner size limit.
	// Pending starts/restarts grace; Active cancels it; Unchanged preserves it.
	ObserveStdout   func(string) (CompletionObservation, error)
	CompletionGrace time.Duration
	// Test seam: pause at the drained-output decision before checking input/reap.
	afterOutputDrain func()
}

func (r OSRunner) Run(ctx context.Context, name string, args []string, cwd string, stdin string) (Result, error) {
	cmd, err := commandContext(ctx, name, args)
	if err != nil {
		return Result{ExitCode: 1}, fmt.Errorf("run %s: %w", name, err)
	}
	attempt, err := beginAttemptScope(ctx, cmd)
	if err != nil {
		return Result{ExitCode: 1}, fmt.Errorf("prepare %s scope: %w", name, err)
	}
	cmd.Dir = cwd
	baseEnv := prependPathEnvironment(ctx, jobEnvironment(ctx, targetEnvironment(cmd.Environ(), r.KeepTerminalEnv)))
	cmd.Env = applyEnvOverrides(baseEnv, r.Env, r.EnvRemoved)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}

	var stdout bytes.Buffer
	var stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	var completionStopped bool
	if r.ObserveStdout == nil {
		if attempt != nil {
			if err = cmd.Start(); err == nil {
				attempt.startWatch()
				err = cmd.Wait()
			}
		} else {
			err = cmd.Run()
		}
	} else {
		completionStopped, err = r.runObserved(ctx, cmd, &stdout, attempt)
	}
	var scopeOutcome attemptResult
	if attempt != nil {
		scopeOutcome = attempt.end()
	}

	stdoutText := stdout.String()
	stderrText := stderr.String()
	result := Result{
		MemoryGuard:       scopeOutcome.memoryGuard,
		Memory:            scopeOutcome.memory,
		LeftRunning:       scopeOutcome.leftRunning,
		ExitCode:          0,
		Stdout:            stdoutText,
		Stderr:            stderrText,
		RawStdout:         stdoutText,
		RawStderr:         stderrText,
		CompletionStopped: completionStopped,
	}
	if err == nil {
		return result, nil
	}

	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		result.ExitCode = exitErr.ExitCode()
		return result, nil
	}

	result.ExitCode = 1
	return result, fmt.Errorf("run %s: %w", name, err)
}
