package app

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/nklisch/peeragent/internal/executil"
	"github.com/nklisch/peeragent/internal/input"
)

func TestEveryTargetAppliesConfiguredPathPrepend(t *testing.T) {
	root := t.TempDir()
	shims := filepath.Join(t.TempDir(), "heavy-shims")
	if err := os.MkdirAll(shims, 0o755); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"codex", "claude", "agy", "pi"} {
		if runtime.GOOS == "windows" {
			name += ".exe"
		}
		if err := os.WriteFile(filepath.Join(root, name), data, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	cfgBytes, err := json.Marshal(map[string][]string{"path_prepend": {shims}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, cfgBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(executil.ConfigEnvVar, cfgPath)
	t.Setenv("PATH", root+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("PEERAGENT_TERMINAL_ENV_HELPER", "1")
	t.Setenv("PEERAGENT_GEMINI_ON_WINDOWS", "1")

	sep := string(os.PathListSeparator)
	for _, targetAgent := range []string{"codex", "claude", "gemini", "zai"} {
		t.Run(targetAgent, func(t *testing.T) {
			delegation := input.Delegation{CWD: root, Agent: targetAgent, TaskText: "dump env"}
			res, err := (targetExecutor{}).Execute(executil.WithJobContext(context.Background(), "fixture-job", root), delegation)
			if err != nil || res.ExitCode != 0 {
				t.Fatalf("target execution: %#v %v", res, err)
			}
			var env map[string]string
			if err := json.Unmarshal([]byte(res.Stdout), &env); err != nil {
				t.Fatalf("fake target stdout: %q %v", res.Stdout, err)
			}
			if !strings.HasPrefix(env["PATH"], shims+sep) {
				t.Fatalf("PATH = %q, want prefix %q", env["PATH"], shims+sep)
			}
			if env[executil.PathPrependEnvVar] != shims {
				t.Fatalf("%s = %q, want %q", executil.PathPrependEnvVar, env[executil.PathPrependEnvVar], shims)
			}
			if targetAgent == "claude" && runtime.GOOS != "windows" && env["CLAUDE_ENV_FILE"] == "" {
				t.Fatal("expected CLAUDE_ENV_FILE for Claude target with path_prepend")
			}
		})
	}
}

func TestTargetExecutorRefusesInvalidMachineConfig(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(cfgPath, []byte(`{"path_prepend": ["not-absolute"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(executil.ConfigEnvVar, cfgPath)
	res, err := (targetExecutor{}).Execute(context.Background(), input.Delegation{
		CWD:      t.TempDir(),
		Agent:    "codex",
		TaskText: "test",
	})
	if err == nil || res.ExitCode != 2 {
		t.Fatalf("expected exit 2 config error, got res=%#v err=%v", res, err)
	}
	if !strings.Contains(res.FailureMessage, cfgPath) {
		t.Fatalf("FailureMessage = %q, want config path", res.FailureMessage)
	}
}
