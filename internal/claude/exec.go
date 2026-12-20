package claude

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"

	"github.com/nklisch/peeragent/internal/executil"
)

type Result = executil.Result

type Options struct {
	KeepTerminalEnv bool
	CWD             string
	Prompt          string
	FullAccess      bool
	Effort          string
	Model           string
	Resume          string
}

var lookPath = exec.LookPath

func Exec(ctx context.Context, opts Options) (Result, error) {
	runner := executil.OSRunner{KeepTerminalEnv: opts.KeepTerminalEnv}
	if dirs := executil.PathPrepend(ctx); len(dirs) > 0 && runtime.GOOS != "windows" {
		envFile, err := writeClaudeEnvFile(dirs, os.Getenv("CLAUDE_ENV_FILE"))
		if err != nil {
			return Result{ExitCode: 1}, err
		}
		defer os.Remove(envFile)
		runner.Env = []string{"CLAUDE_ENV_FILE=" + envFile}
	}
	return ExecWithRunner(ctx, runner, opts)
}

// writeClaudeEnvFile writes a private shell snippet sourced by Claude Code's
// Bash tool after its login-shell snapshot, keeping configured shim directories
// ahead of PATH entries added by ~/.bashrc.
func writeClaudeEnvFile(dirs []string, prior string) (string, error) {
	file, err := os.CreateTemp("", "peeragent-claude-env-*.sh")
	if err != nil {
		return "", fmt.Errorf("create Claude env file: %w", err)
	}
	path := file.Name()
	var body strings.Builder
	if strings.TrimSpace(prior) != "" {
		quotedPrior := shellSingleQuote(prior)
		body.WriteString("if [ -r " + quotedPrior + " ]; then . " + quotedPrior + "; fi\n")
	}
	joined := strings.Join(dirs, string(os.PathListSeparator))
	body.WriteString("export PATH=" + shellSingleQuote(joined) + ":\"$PATH\"\n")
	if err := file.Chmod(0o600); err != nil {
		_ = file.Close()
		_ = os.Remove(path)
		return "", fmt.Errorf("chmod Claude env file: %w", err)
	}
	if _, err := file.WriteString(body.String()); err != nil {
		_ = file.Close()
		_ = os.Remove(path)
		return "", fmt.Errorf("write Claude env file: %w", err)
	}
	if err := file.Close(); err != nil {
		_ = os.Remove(path)
		return "", fmt.Errorf("close Claude env file: %w", err)
	}
	return path, nil
}

func shellSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func ExecWithRunner(ctx context.Context, run executil.Runner, opts Options) (Result, error) {
	path, err := lookPath("claude")
	if err != nil {
		return Result{ExitCode: 127}, errors.New("Claude CLI not found in PATH")
	}
	result, err := run.Run(ctx, path, buildArgs(opts), opts.CWD, "")
	normalizeJSONResult(&result)
	if result.RawStdout != "" {
		result.AgentLogPath = writeAgentLog(executil.JobDir(ctx), result.RawStdout)
	}
	return result, err
}

func buildArgs(opts Options) []string {
	args := []string{
		"--print",
		"--output-format", "json",
		"--add-dir", opts.CWD,
	}
	if opts.FullAccess {
		args = append(args, "--dangerously-skip-permissions")
	} else {
		args = append(args, "--permission-mode", "auto")
	}
	if opts.Model != "" {
		args = append(args, "--model", opts.Model)
	}
	if opts.Resume != "" {
		args = append(args, "--resume", opts.Resume)
	}
	if opts.Effort == "" {
		opts.Effort = "xhigh"
	}
	args = append(args, "--effort", opts.Effort)
	return append(args, opts.Prompt)
}

// Claude Code wraps gateway messages in its JSON error result.
var gatewayLimit = regexp.MustCompile(`Claude gateway: (pool|account) usage limit \((claude|fable|opus|sonnet|haiku)\)`)

type claudeJSONResult struct {
	IsError   bool                 `json:"is_error"`
	Result    string               `json:"result"`
	SessionID string               `json:"session_id"`
	Usage     *executil.TokenUsage `json:"usage"`
}

func normalizeJSONResult(result *Result) {
	if result.RawStdout == "" {
		result.RawStdout = result.Stdout
	}
	trimmed := strings.TrimSpace(result.Stdout)
	if trimmed == "" || !strings.HasPrefix(trimmed, "{") {
		return
	}
	var parsed claudeJSONResult
	if err := json.Unmarshal([]byte(trimmed), &parsed); err != nil {
		return
	}
	result.TurnStarted = parsed.SessionID != "" || parsed.Result != ""
	if parsed.SessionID != "" {
		result.AgentSession = parsed.SessionID
	}
	if parsed.Usage != nil {
		usage := *parsed.Usage
		result.Usage = &usage
	}
	if parsed.IsError {
		if match := gatewayLimit.FindStringSubmatch(parsed.Result); match != nil {
			result.UsageLimited = true
			result.UsageScope, result.UsageGroup = match[1], match[2]
			result.FailureMessage = match[0]
		}
	}
	if parsed.Result != "" {
		result.Stdout = parsed.Result
		result.FinalMessage = parsed.Result
	}
}

// writeAgentLog writes Claude's raw result into the job folder as the first
// unused claude-N.log, private to the user. Outside a job, when raw is empty,
// or if the job folder was removed, it returns "" without recreating the folder.
func writeAgentLog(dir, raw string) string {
	if dir == "" || strings.TrimSpace(raw) == "" {
		return ""
	}
	content := raw
	if !strings.HasSuffix(content, "\n") {
		content += "\n"
	}
	for n := 1; n <= 1000; n++ {
		path := filepath.Join(dir, fmt.Sprintf("claude-%d.log", n))
		file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if errors.Is(err, fs.ErrExist) {
			continue
		}
		if err != nil {
			return ""
		}
		_, writeErr := file.WriteString(content)
		closeErr := file.Close()
		if writeErr != nil || closeErr != nil {
			_ = os.Remove(path)
			return ""
		}
		return path
	}
	return ""
}
