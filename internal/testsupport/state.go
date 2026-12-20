package testsupport

import (
	"fmt"
	"os"
	"path/filepath"
)

// RunWithPrivateState prevents test delegations from writing fake jobs or
// sessions into the user's lookup index, or reading the user's account pool. Helper subprocesses inherit this
// directory so they share their parent's job controls without creating orphans
// when a process-lifecycle test intentionally terminates a helper.
func RunWithPrivateState(run func() int) int {
	// Tests launched by a real job must not inspect or announce that job's inbox.
	// Intentional fake CLI/target subprocesses enter their helpers before here.
	for _, key := range []string{"PEERAGENT_JOB_ID", "PEERAGENT_JOB_DIR", "CLAUDECODE", "CLAUDE_PID", "CLAUDE_CODE_MESSAGING_SOCKET", "CLAUDE_CODE_MESSAGING_TOKEN", "CLAUDE_CODE_SESSION_ID", "CLAUDE_CODE_SESSION_NAME", "CLAUDE_SESSION_NAME", "ANTIGRAVITY_AGENT"} {
		if err := os.Unsetenv(key); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
	}
	if os.Getenv("PEERAGENT_TEST_PRIVATE_STATE") == "1" {
		return run()
	}
	root, err := os.MkdirTemp("", "peeragent-test-state-*")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer os.RemoveAll(root)
	if err := os.Setenv("PEERAGENT_STATE_DIR", root); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if err := os.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(root, "claude-config")); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	// Nor may a test's Gemini or Codex job see, or change, the user's account pool.
	if err := os.Setenv("PEERAGENT_AGY_POOL_DIR", filepath.Join(root, "agy-pool")); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if err := os.Setenv("PEERAGENT_CODEX_POOL_DIR", filepath.Join(root, "codex-pool")); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if err := os.Setenv("CODEX_HOME", filepath.Join(root, "codex-home")); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if err := os.Setenv("PEERAGENT_CONFIG", filepath.Join(root, "config.json")); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if err := os.Setenv("PEERAGENT_TEST_PRIVATE_STATE", "1"); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return run()
}
