package input

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nklisch/peeragent/internal/agent"
)

func TestParseArgs(t *testing.T) {
	req, err := Parse([]string{"implement", "the", "thing"}, nil, fixedCWD)
	if err != nil {
		t.Fatal(err)
	}
	if req.TaskText != "implement the thing" {
		t.Fatalf("TaskText = %q", req.TaskText)
	}
	if req.CWD != absoluteFixturePath(t, "/repo") {
		t.Fatalf("CWD = %q", req.CWD)
	}
}

func TestParsePromptFile(t *testing.T) {
	file := writeTempPrompt(t, "from file\n")
	req, err := Parse([]string{"--prompt-file", file}, nil, fixedCWD)
	if err != nil {
		t.Fatal(err)
	}
	if req.TaskText != "from file" {
		t.Fatalf("TaskText = %q", req.TaskText)
	}
}

func TestParseStdin(t *testing.T) {
	req, err := Parse(nil, strings.NewReader("from stdin\n"), fixedCWD)
	if err != nil {
		t.Fatal(err)
	}
	if req.TaskText != "from stdin" {
		t.Fatalf("TaskText = %q", req.TaskText)
	}
}

func TestParseCombinesArgsAndStdin(t *testing.T) {
	req, err := Parse([]string{"task"}, strings.NewReader("ctx"), fixedCWD)
	if err != nil {
		t.Fatal(err)
	}
	want := "task\n\nctx"
	if req.TaskText != want {
		t.Fatalf("TaskText = %q, want %q", req.TaskText, want)
	}
}

func TestParseCombinesInputs(t *testing.T) {
	file := writeTempPrompt(t, "from file")
	req, err := Parse([]string{"prefix", "--prompt-file", file}, strings.NewReader("from stdin"), fixedCWD)
	if err != nil {
		t.Fatal(err)
	}
	want := "prefix\n\nfrom file\n\nfrom stdin"
	if req.TaskText != want {
		t.Fatalf("TaskText = %q, want %q", req.TaskText, want)
	}
}

func TestParseReadsNonTTYStdinFile(t *testing.T) {
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()

	if _, err := writer.WriteString("from pipe\n"); err != nil {
		writer.Close()
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}

	req, err := Parse(nil, reader, fixedCWD)
	if err != nil {
		t.Fatal(err)
	}
	if req.TaskText != "from pipe" {
		t.Fatalf("TaskText = %q", req.TaskText)
	}
}

func TestParseSkipsNonTTYStdinFileWhenTaskTextExists(t *testing.T) {
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	defer writer.Close()

	req, err := Parse([]string{"task"}, reader, fixedCWD)
	if err != nil {
		t.Fatal(err)
	}
	if req.TaskText != "task" {
		t.Fatalf("TaskText = %q", req.TaskText)
	}
}

func TestParseSkipsTTYStdinFile(t *testing.T) {
	tty := openTestTTY(t)
	defer tty.Close()

	req, err := Parse([]string{"task"}, tty, fixedCWD)
	if err != nil {
		t.Fatal(err)
	}
	if req.TaskText != "task" {
		t.Fatalf("TaskText = %q", req.TaskText)
	}
}

func TestParseCWDOverride(t *testing.T) {
	req, err := Parse([]string{"--cwd", "/other", "task"}, nil, fixedCWD)
	if err != nil {
		t.Fatal(err)
	}
	if req.CWD != absoluteFixturePath(t, "/other") {
		t.Fatalf("CWD = %q", req.CWD)
	}
}

func TestParseFullAccess(t *testing.T) {
	req, err := Parse([]string{"--full-access", "task"}, nil, fixedCWD)
	if err != nil {
		t.Fatal(err)
	}
	if !req.FullAccess {
		t.Fatal("expected FullAccess")
	}
}

func TestParseSandbox(t *testing.T) {
	req, err := Parse([]string{"--sandbox", "task"}, nil, fixedCWD)
	if err != nil {
		t.Fatal(err)
	}
	if req.TaskText != "task" {
		t.Fatalf("TaskText = %q", req.TaskText)
	}
	if req.FullAccess || req.Worktree {
		t.Fatalf("unexpected access flags: FullAccess=%v Worktree=%v", req.FullAccess, req.Worktree)
	}
}

func TestParseRejectsSandboxWithFullAccess(t *testing.T) {
	_, err := Parse([]string{"--sandbox", "--full-access", "task"}, nil, fixedCWD)
	if err == nil {
		t.Fatal("expected error")
	}
}

func TestParseRejectsSandboxWithWorktree(t *testing.T) {
	_, err := Parse([]string{"--sandbox", "--worktree", "task"}, nil, fixedCWD)
	if err == nil {
		t.Fatal("expected error")
	}
}

func TestParseDefaultsAgentCodex(t *testing.T) {
	req, err := Parse([]string{"task"}, nil, fixedCWD)
	if err != nil {
		t.Fatal(err)
	}
	if req.Agent != "codex" {
		t.Fatalf("Agent = %q", req.Agent)
	}
}

func TestParseAgentGemini(t *testing.T) {
	req, err := Parse([]string{"--agent", "gemini", "task"}, nil, fixedCWD)
	if err != nil {
		t.Fatal(err)
	}
	if req.Agent != "gemini" {
		t.Fatalf("Agent = %q", req.Agent)
	}
}

func TestParseAgentClaude(t *testing.T) {
	req, err := Parse([]string{"--agent", "claude", "task"}, nil, fixedCWD)
	if err != nil {
		t.Fatal(err)
	}
	if req.Agent != "claude" {
		t.Fatalf("Agent = %q", req.Agent)
	}
}

func TestParseAgentZAI(t *testing.T) {
	req, err := Parse([]string{"--agent", "z.ai", "task"}, nil, fixedCWD)
	if err != nil {
		t.Fatal(err)
	}
	if req.Agent != "zai" {
		t.Fatalf("Agent = %q", req.Agent)
	}
	if req.Effort != "high" {
		t.Fatalf("Effort = %q", req.Effort)
	}
	if req.Model != "glm-5.2" {
		t.Fatalf("Model = %q", req.Model)
	}
}

func TestParseAgentGLMAlias(t *testing.T) {
	req, err := Parse([]string{"--agent", "glm-5.2", "task"}, nil, fixedCWD)
	if err != nil {
		t.Fatal(err)
	}
	if req.Agent != "zai" {
		t.Fatalf("Agent = %q", req.Agent)
	}
}

func TestParseAgentAliasesMatchRegistry(t *testing.T) {
	for _, definition := range agent.Definitions() {
		for _, alias := range definition.Aliases {
			args := []string{"--agent", alias, "task"}
			if alias == "" {
				args = []string{"task"}
			} // Empty registry alias means the omitted flag; explicit empty values are usage errors.
			req, err := Parse(args, nil, fixedCWD)
			if err != nil {
				t.Fatalf("Parse alias %q: %v", alias, err)
			}
			if req.Agent != string(definition.ID) {
				t.Fatalf("Parse alias %q = %q, want %q", alias, req.Agent, definition.ID)
			}
		}
	}
}

func TestParseRejectsUnsupportedAgent(t *testing.T) {
	_, err := Parse([]string{"--agent", "llama", "task"}, nil, fixedCWD)
	if err == nil {
		t.Fatal("expected error")
	}
	if got := err.Error(); got != "--agent must be codex, gemini, claude, or zai" {
		t.Fatalf("error = %q, want established agent error", got)
	}
}

func TestParseWorktree(t *testing.T) {
	req, err := Parse([]string{"--worktree", "task"}, nil, fixedCWD)
	if err != nil {
		t.Fatal(err)
	}
	if !req.Worktree {
		t.Fatal("expected Worktree")
	}
}

func TestParseProfile(t *testing.T) {
	req, err := Parse([]string{"--profile", "peeragent", "task"}, nil, fixedCWD)
	if err != nil {
		t.Fatal(err)
	}
	if req.Profile != "peeragent" {
		t.Fatalf("Profile = %q", req.Profile)
	}
}

func TestParseProfileRequiresValue(t *testing.T) {
	_, err := Parse([]string{"--profile"}, nil, fixedCWD)
	if err == nil {
		t.Fatal("expected error")
	}
}

func TestParseDefaultsEffortHighForCodex(t *testing.T) {
	req, err := Parse([]string{"task"}, nil, fixedCWD)
	if err != nil {
		t.Fatal(err)
	}
	if req.Effort != "high" {
		t.Fatalf("Effort = %q", req.Effort)
	}
}

func TestCodexModelDefaultEffortAndOverride(t *testing.T) {
	for _, tc := range []struct {
		model, want string
	}{
		{"terra", "xhigh"}, {"gpt6.1-terra", "xhigh"}, {"gpt-6.1-terra", "xhigh"},
		{"gpt5.6-terra", "xhigh"}, {"gpt-5.6-terra", "xhigh"},
		{"luna", "xhigh"}, {"gpt6-luna", "xhigh"}, {"gpt-6-luna", "xhigh"},
		{"gpt5.6-luna", "xhigh"}, {"gpt-5.6-luna", "xhigh"},
		{"sol", "high"}, {"gpt-6-sol", "high"}, {"gpt-5.6-sol", "high"},
		{"astra", "high"}, {"gpt-6.2-astra", "high"}, {"gpt-6-astra", "high"},
		{"gpt-6.2-sol", "high"}, {"gpt-6.1-sol", "high"},
	} {
		t.Run(tc.model, func(t *testing.T) {
			for _, effort := range []string{"", "low"} {
				args := []string{"--model", tc.model}
				want := tc.want
				if effort != "" {
					args = append(args, "--effort", effort)
					want = effort
				}
				req, err := Parse(append(args, "task"), nil, fixedCWD)
				if err != nil || req.Effort != want {
					t.Fatalf("effort override %q: got %q, want %q, error %v", effort, req.Effort, want, err)
				}
			}
		})
	}
}

func TestParseDefaultsEffortXHighForClaude(t *testing.T) {
	req, err := Parse([]string{"--agent", "claude", "task"}, nil, fixedCWD)
	if err != nil {
		t.Fatal(err)
	}
	if req.Effort != "xhigh" {
		t.Fatalf("Effort = %q", req.Effort)
	}
}

func TestParseDefaultsGeminiModelAndEffort(t *testing.T) {
	req, err := Parse([]string{"--agent", "gemini", "task"}, nil, fixedCWD)
	if err != nil {
		t.Fatal(err)
	}
	if req.Model != "gemini-4-neon" {
		t.Fatalf("Model = %q, want gemini-4-neon", req.Model)
	}
	if req.Effort != "high" {
		t.Fatalf("Effort = %q", req.Effort)
	}
}

func TestParseEffortHigh(t *testing.T) {
	req, err := Parse([]string{"--effort", "high", "task"}, nil, fixedCWD)
	if err != nil {
		t.Fatal(err)
	}
	if req.Effort != "high" {
		t.Fatalf("Effort = %q", req.Effort)
	}
}

func TestParseEffortXHighForCodex(t *testing.T) {
	req, err := Parse([]string{"--effort", "xhigh", "task"}, nil, fixedCWD)
	if err != nil {
		t.Fatal(err)
	}
	if req.Effort != "xhigh" {
		t.Fatalf("Effort = %q", req.Effort)
	}
}

func TestParseEffortXHighBeforeAgentForCodex(t *testing.T) {
	req, err := Parse([]string{"--effort", "xhigh", "--agent", "codex", "task"}, nil, fixedCWD)
	if err != nil {
		t.Fatal(err)
	}
	if req.Effort != "xhigh" {
		t.Fatalf("Effort = %q", req.Effort)
	}
}

func TestParseEffortLowForCodex(t *testing.T) {
	req, err := Parse([]string{"--effort", "low", "task"}, nil, fixedCWD)
	if err != nil {
		t.Fatal(err)
	}
	if req.Effort != "low" {
		t.Fatalf("Effort = %q", req.Effort)
	}
}

func TestParseRejectsUnsupportedEffort(t *testing.T) {
	_, err := Parse([]string{"--effort", "minimal", "task"}, nil, fixedCWD)
	if err == nil {
		t.Fatal("expected error")
	}
}

func TestParseEffortXHighForClaude(t *testing.T) {
	req, err := Parse([]string{"--agent", "claude", "--effort", "xhigh", "task"}, nil, fixedCWD)
	if err != nil {
		t.Fatal(err)
	}
	if req.Effort != "xhigh" {
		t.Fatalf("Effort = %q", req.Effort)
	}
}

func TestParseEffortHighForClaude(t *testing.T) {
	req, err := Parse([]string{"--agent", "claude", "--effort", "high", "task"}, nil, fixedCWD)
	if err != nil {
		t.Fatal(err)
	}
	if req.Effort != "high" {
		t.Fatalf("Effort = %q", req.Effort)
	}
}

func TestParseRejectsMediumEffortForClaude(t *testing.T) {
	_, err := Parse([]string{"--agent", "claude", "--effort", "medium", "task"}, nil, fixedCWD)
	if err == nil {
		t.Fatal("expected error")
	}
}

func TestParseGeminiEfforts(t *testing.T) {
	for _, effort := range []string{"low", "medium", "high", "xhigh"} {
		t.Run("neon/"+effort, func(t *testing.T) {
			req, err := Parse([]string{"--agent", "gemini", "--effort", effort, "task"}, nil, fixedCWD)
			if err != nil {
				t.Fatal(err)
			}
			if req.Effort != effort {
				t.Fatalf("Effort = %q", req.Effort)
			}
		})
	}
	for _, effort := range []string{"low", "medium", "high"} {
		t.Run("carbon/"+effort, func(t *testing.T) {
			req, err := Parse([]string{"--agent", "gemini", "--model", "carbon", "--effort", effort, "task"}, nil, fixedCWD)
			if err != nil {
				t.Fatal(err)
			}
			if req.Effort != effort {
				t.Fatalf("Effort = %q", req.Effort)
			}
		})
	}
}

func TestParseGeminiOpusEfforts(t *testing.T) {
	req, err := Parse([]string{"--agent", "gemini", "--model", "opus", "task"}, nil, fixedCWD)
	if err != nil || req.Effort != "high" {
		t.Fatalf("default: %#v %v", req, err)
	}
	if _, err := Parse([]string{"--agent", "gemini", "--model", "opus", "--effort", "xhigh", "task"}, nil, fixedCWD); err == nil {
		t.Fatal("expected error for opus through agy with xhigh")
	}
}

func TestParseRejectsXHighEffortForGeminiCarbon(t *testing.T) {
	_, err := Parse([]string{"--agent", "gemini", "--model", "carbon", "--effort", "xhigh", "task"}, nil, fixedCWD)
	if err == nil {
		t.Fatal("expected error for carbon with xhigh")
	}
}

func TestParseEffortXHighForZAI(t *testing.T) {
	req, err := Parse([]string{"--agent", "zai", "--effort", "xhigh", "task"}, nil, fixedCWD)
	if err != nil {
		t.Fatal(err)
	}
	if req.Effort != "xhigh" {
		t.Fatalf("Effort = %q", req.Effort)
	}
}

func TestParseRejectsUnsupportedEffortForZAI(t *testing.T) {
	_, err := Parse([]string{"--agent", "zai", "--effort", "low", "task"}, nil, fixedCWD)
	if err == nil {
		t.Fatal("expected error")
	}
}

func TestParseClaudeModel(t *testing.T) {
	for _, model := range []string{"fable", "opus"} {
		t.Run(model, func(t *testing.T) {
			req, err := Parse([]string{"--agent", "claude", "--model", model, "task"}, nil, fixedCWD)
			if err != nil {
				t.Fatal(err)
			}
			if req.Model != model {
				t.Fatalf("Model = %q", req.Model)
			}
		})
	}
}

func TestParseResume(t *testing.T) {
	req, err := Parse([]string{"--resume", "session-1", "task"}, nil, fixedCWD)
	if err != nil {
		t.Fatal(err)
	}
	if req.Resume != "session-1" {
		t.Fatalf("Resume = %q", req.Resume)
	}
}

func TestParseResumeRequiresValue(t *testing.T) {
	_, err := Parse([]string{"--resume"}, nil, fixedCWD)
	if err == nil {
		t.Fatal("expected error")
	}
}

func TestParseClaudeModelBeforeAgent(t *testing.T) {
	req, err := Parse([]string{"--model", "sonnet", "--agent", "claude", "task"}, nil, fixedCWD)
	if err != nil {
		t.Fatal(err)
	}
	if req.Model != "sonnet" {
		t.Fatalf("Model = %q", req.Model)
	}
}

func TestParseRejectsUnsupportedClaudeModel(t *testing.T) {
	_, err := Parse([]string{"--agent", "claude", "--model", "llama", "task"}, nil, fixedCWD)
	if err == nil {
		t.Fatal("expected error")
	}
}

func TestParseGeminiModels(t *testing.T) {
	tests := map[string]string{
		"neon":            "gemini-4-neon",
		"gemini-4-neon":   "gemini-4-neon",
		"carbon":          "gemini-4-carbon",
		"gemini-4-carbon": "gemini-4-carbon",
		"opus":            "claude-opus-5-5",
		"claude-opus-5-5": "claude-opus-5-5",
	}
	for input, want := range tests {
		t.Run(input, func(t *testing.T) {
			req, err := Parse([]string{"--agent", "gemini", "--model", input, "task"}, nil, fixedCWD)
			if err != nil {
				t.Fatal(err)
			}
			if req.Model != want {
				t.Fatalf("Model = %q, want %q", req.Model, want)
			}
		})
	}
}

func TestParseRejectsUnsupportedGeminiModel(t *testing.T) {
	for _, model := range []string{"ultra", "flash", "pro", "argon", "hydrogen", "orchestrator", "gemini-3.8-flash", "gemini-4-argon"} {
		t.Run(model, func(t *testing.T) {
			if _, err := Parse([]string{"--agent", "gemini", "--model", model, "task"}, nil, fixedCWD); err == nil {
				t.Fatalf("expected error for unsupported gemini model %q", model)
			}
		})
	}
}

func TestParseZAIModel(t *testing.T) {
	req, err := Parse([]string{"--agent", "zai", "--model", "zai/glm-5.2", "task"}, nil, fixedCWD)
	if err != nil {
		t.Fatal(err)
	}
	if req.Model != "glm-5.2" {
		t.Fatalf("Model = %q", req.Model)
	}
}

func TestParseRejectsUnsupportedZAIModel(t *testing.T) {
	_, err := Parse([]string{"--agent", "zai", "--model", "glm-5.1", "task"}, nil, fixedCWD)
	if err == nil {
		t.Fatal("expected error")
	}
}

func TestParseCodexModels(t *testing.T) {
	tests := map[string]string{
		"astra":           "gpt-6.2-astra",
		"gpt6.2-astra":    "gpt-6.2-astra",
		"gpt-6.2-astra":   "gpt-6.2-astra",
		" GPT-6.2-ASTRA ": "gpt-6.2-astra",
		"gpt6-astra":      "gpt-6-astra",
		"gpt-6-astra":     "gpt-6-astra",
		"luna":            "gpt-6-luna",
		"gpt6-luna":       "gpt-6-luna",
		"gpt-6-luna":      "gpt-6-luna",
		" GPT-6-LUNA ":    "gpt-6-luna",
		"gpt5.6-luna":     "gpt-5.6-luna",
		"gpt-5.6-luna":    "gpt-5.6-luna",
		"terra":           "gpt-6.1-terra",
		"gpt6.1-terra":    "gpt-6.1-terra",
		"gpt-6.1-terra":   "gpt-6.1-terra",
		"gpt5.6-terra":    "gpt-5.6-terra",
		"gpt-5.6-terra":   "gpt-5.6-terra",
		"sol":             "gpt-6.2-sol",
		"gpt6.2-sol":      "gpt-6.2-sol",
		"gpt-6.2-sol":     "gpt-6.2-sol",
		"gpt6.1-sol":      "gpt-6.1-sol",
		"gpt-6.1-sol":     "gpt-6.1-sol",
		" GPT-6.1-SOL ":   "gpt-6.1-sol",
		"gpt6-sol":        "gpt-6-sol",
		"gpt-6-sol":       "gpt-6-sol",
		" GPT-6-SOL ":     "gpt-6-sol",
		"gpt5.6-sol":      "gpt-5.6-sol",
		"gpt-5.6-sol":     "gpt-5.6-sol",
	}
	for inputModel, want := range tests {
		t.Run(inputModel, func(t *testing.T) {
			req, err := Parse([]string{"--model", inputModel, "task"}, nil, fixedCWD)
			if err != nil {
				t.Fatal(err)
			}
			if req.Model != want {
				t.Fatalf("Model = %q, want %q", req.Model, want)
			}
		})
	}
}

func TestParseRejectsUnsupportedModelForCodex(t *testing.T) {
	_, err := Parse([]string{"--model", "opus", "task"}, nil, fixedCWD)
	if err == nil {
		t.Fatal("expected error")
	}
}

func TestParseAsync(t *testing.T) {
	req, err := Parse([]string{"--async", "task"}, nil, fixedCWD)
	if err != nil {
		t.Fatal(err)
	}
	if !req.Async {
		t.Fatal("expected Async")
	}
}

func TestParseJobRun(t *testing.T) {
	req, err := Parse([]string{"--job-run", validJobID, "task"}, nil, fixedCWD)
	if err != nil {
		t.Fatal(err)
	}
	if req.JobRunID != validJobID {
		t.Fatalf("JobRunID = %q", req.JobRunID)
	}
}

func TestParseJobRunAllowsEmptyTaskText(t *testing.T) {
	req, err := Parse([]string{"--job-run", validJobID}, nil, fixedCWD)
	if err != nil {
		t.Fatal(err)
	}
	if req.TaskText != "" {
		t.Fatalf("TaskText = %q", req.TaskText)
	}
	if req.JobRunID != validJobID {
		t.Fatalf("JobRunID = %q", req.JobRunID)
	}
}

func TestParseStatus(t *testing.T) {
	req, err := Parse([]string{"--status", validJobID, "ignored"}, nil, fixedCWD)
	if err != nil {
		t.Fatal(err)
	}
	if req.StatusJobID != validJobID {
		t.Fatalf("StatusJobID = %q", req.StatusJobID)
	}
}

func TestParseResult(t *testing.T) {
	req, err := Parse([]string{"--result", validJobID, "ignored"}, nil, fixedCWD)
	if err != nil {
		t.Fatal(err)
	}
	if req.ResultJobID != validJobID {
		t.Fatalf("ResultJobID = %q", req.ResultJobID)
	}
}

func TestParseWait(t *testing.T) {
	req, err := Parse([]string{"--wait", validJobID}, nil, fixedCWD)
	if err != nil {
		t.Fatal(err)
	}
	if req.WaitJobID != validJobID {
		t.Fatalf("WaitJobID = %q", req.WaitJobID)
	}
}

func TestParseCancel(t *testing.T) {
	req, err := Parse([]string{"--cancel", validJobID}, nil, fixedCWD)
	if err != nil {
		t.Fatal(err)
	}
	if req.CancelJobID != validJobID {
		t.Fatalf("CancelJobID = %q", req.CancelJobID)
	}
}

func TestParseRejectsMalformedJobIDsAtCLIInputBoundary(t *testing.T) {
	invalidIDs := []string{
		"../escape",
		"..",
		".",
		"/absolute/path",
		`a\b`,
		"a/b",
		"not-a-job",
		"20260712T123456Z-deadbeeg",
		"20260712T12345Z-deadbeef",
		"20261340T123456Z-deadbeef",
		"20260712T123456Z-deadbeef\x00",
		"20260712T123456Z-😀😀😀😀",
	}
	for _, flag := range []string{"--job-run", "--status", "--result", "--wait", "--cancel"} {
		for _, id := range invalidIDs {
			if _, err := Parse([]string{flag, id}, nil, fixedCWD); err == nil {
				t.Errorf("Parse(%s, %q) accepted malformed id", flag, id)
			}
		}
	}
}

func TestParseRequiresTaskText(t *testing.T) {
	_, err := Parse(nil, nil, fixedCWD)
	if err == nil {
		t.Fatal("expected error")
	}
}

const validJobID = "20260712T123456Z-deadbeef"

func fixedCWD() (string, error) {
	return "/repo", nil
}

func writeTempPrompt(t *testing.T, content string) string {
	t.Helper()
	file, err := os.CreateTemp(t.TempDir(), "prompt-*")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString(content); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	return file.Name()
}

func openTestTTY(t *testing.T) *os.File {
	t.Helper()

	for _, path := range []string{"/dev/ptmx", "/dev/tty"} {
		file, err := os.OpenFile(path, os.O_RDWR, 0)
		if err != nil {
			continue
		}
		info, err := file.Stat()
		if err != nil {
			file.Close()
			continue
		}
		if info.Mode()&os.ModeCharDevice == 0 {
			file.Close()
			continue
		}
		return file
	}

	t.Skip("no TTY-like test device available")
	return nil
}

func TestOptionBoundary(t *testing.T) {
	for _, flag := range []string{"--list", "--background", "-typo"} {
		_, err := Parse([]string{flag, "task"}, nil, fixedCWD)
		if err == nil || !strings.Contains(err.Error(), "valid options:") {
			t.Fatalf("%s: %v", flag, err)
		}
	}
	for _, flag := range []string{"--cwd", "--agent", "--prompt-file", "--profile", "--effort", "--model", "--resume", "--job-run", "--status", "--result", "--wait", "--cancel", "--retry-capacity", "--capacity-backoff"} {
		for _, args := range [][]string{{flag}, {flag, ""}, {flag, "  "}, {flag, "--cwd", "/repo"}} {
			if _, err := Parse(args, nil, fixedCWD); err == nil {
				t.Fatalf("accepted %q", args)
			}
		}
	}
	req, err := Parse([]string{"--", "--list", "-task", "--cwd"}, nil, fixedCWD)
	if err != nil || req.TaskText != "--list -task --cwd" {
		t.Fatalf("escaped task: %#v, %v", req, err)
	}
}

func TestCapacityRetryOptions(t *testing.T) {
	for _, args := range [][]string{
		{"--retry-capacity", "1", "task"}, {"--async", "--agent", "claude", "--retry-capacity", "1", "task"},
		{"--async", "--retry-capacity", "no", "task"}, {"--async", "--capacity-backoff", "0s", "task"},
		{"--async", "--status", "20000101T000000Z-00000000", "--retry-capacity", "1"},
	} {
		if _, err := Parse(args, nil, fixedCWD); err == nil {
			t.Fatalf("accepted %q", args)
		}
	}
	req, err := Parse([]string{"--async", "--retry-capacity", "12", "--capacity-backoff", "1ms", "task"}, nil, fixedCWD)
	if err != nil || req.RetryCapacity != 12 || req.CapacityBackoff.String() != "1ms" {
		t.Fatalf("retry: %#v %v", req, err)
	}
}

// Keep fixture spelling independent of the host's drive and path separator.
func absoluteFixturePath(t *testing.T, path string) string {
	t.Helper()
	absolute, err := filepath.Abs(path)
	if err != nil {
		t.Fatal(err)
	}
	return absolute
}
