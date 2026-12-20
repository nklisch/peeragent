package main

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/nklisch/peeragent/internal/result"
	"github.com/nklisch/peeragent/internal/testsupport/fakeagy"
)

// fakePiMain acts as Pi's print mode: the final assistant message on stdout,
// after removing the job's worktree when the test asks.
func fakePiMain() {
	if dir := os.Getenv(fakeagy.RemoveBeforeFinalEnv); dir != "" {
		fakeagy.RemoveWorktree(dir)
	}
	os.Stdout.WriteString("the final report")
}

// fakePiEnvironment puts a copy of the test binary on PATH as pi.
func fakePiEnvironment(t *testing.T) {
	t.Helper()
	root, _ := fakeCodexEnvironment(t)
	name := "pi"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	content, err := os.ReadFile(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "bin", name), content, 0o755); err != nil {
		t.Fatal(err)
	}
}

// A job that removes its own worktree before its final message, on every
// runner and on a fresh or resumed turn, keeps its result: --wait returns the
// final message with exit 0, as it does when the worktree stays (the control).
func TestEveryRunnerKeepsItsResultWhenItsWorktreeIsRemoved(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows does not remove a folder that a running process works in, so a job cannot remove its own worktree there")
	}
	runners := []struct {
		name  string
		args  []string
		setup func(t *testing.T)
	}{
		{"codex", []string{"--agent", "codex", "--model", "astra"}, func(t *testing.T) {
			fakeCodexEnvironment(t)
			t.Setenv("PEERAGENT_FAKE_MODE", "final-report")
		}},
		{"gemini", []string{"--agent", "gemini", "--model", "neon"}, func(t *testing.T) {
			fakeAgyEnvironment(t, fakeagy.Script{Reply: "the final report"})
		}},
		{"pi", []string{"--agent", "zai", "--model", "glm-5.2"}, fakePiEnvironment},
	}
	for _, runner := range runners {
		for _, resumed := range []bool{false, true} {
			for _, removed := range []bool{true, false} {
				name := runner.name + map[bool]string{false: "/fresh", true: "/resumed"}[resumed] + map[bool]string{true: "/removed", false: "/kept-control"}[removed]
				t.Run(name, func(t *testing.T) {
					runner.setup(t)
					caller := t.TempDir()
					worktree := filepath.Join(t.TempDir(), "worktree")
					if err := os.Mkdir(worktree, 0o755); err != nil {
						t.Fatal(err)
					}
					if removed {
						t.Setenv(fakeagy.RemoveBeforeFinalEnv, worktree)
					}
					args := append([]string{"--async", "--json", "--cwd", worktree}, runner.args...)
					if resumed {
						registerResumeSession(t, runner.args[1], "earlier-session", worktree)
						args = append(args, "--resume", "earlier-session")
					}
					launched, code := controlExit(t, caller, append(args, "finish the task")...)
					if code != 0 || launched.Metadata.JobID == "" {
						t.Fatalf("launch: %#v exit %d", launched, code)
					}
					got, code := controlExit(t, caller, "--wait", launched.Metadata.JobID, "--cwd", worktree)
					if code != 0 || got.Status != result.StatusSuccess || finalMessage(got) != "the final report" || got.Metadata.IndexedOnly {
						t.Fatalf("wait: status=%s final=%q indexed_only=%v exit=%d summary=%q", got.Status, finalMessage(got), got.Metadata.IndexedOnly, code, got.Summary)
					}
					_, err := os.Stat(worktree)
					if removed != os.IsNotExist(err) {
						left, _ := filepath.Glob(filepath.Join(worktree, ".peeragent", "jobs", "*", "*"))
						t.Fatalf("worktree removed=%v, stat: %v, left %v", removed, err, left)
					}
				})
			}
		}
	}
}
