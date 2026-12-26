//go:build linux

package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nklisch/peeragent/internal/app"
	"github.com/nklisch/peeragent/internal/jobs"
)

// End-to-end Linux systemd user service proof: a job launched with --returns
// parks on both a heavy job and a wait folder, its launching process exits,
// the per-job user service resumes it once with both reasons (while a
// peeragent wait started by hand beside it only listens and changes nothing),
// and the report is handed back.
func TestFollowerServiceOutlivesLauncherAndResumesHeavyAndWait(t *testing.T) {
	if _, err := exec.LookPath("systemd-run"); err != nil {
		t.Skip("systemd-run unavailable")
	}
	if _, err := exec.LookPath("systemctl"); err != nil {
		t.Skip("systemctl unavailable")
	}
	if out, err := exec.Command("systemctl", "--user", "is-system-running").CombinedOutput(); err != nil {
		state := strings.TrimSpace(string(out))
		if state != "running" && state != "degraded" {
			t.Skipf("systemd user manager unavailable (%s: %v)", state, err)
		}
	}

	root := t.TempDir()
	stateDir := filepath.Join(root, "state")
	t.Setenv("PEERAGENT_STATE_DIR", stateDir)
	t.Setenv("HEAVYD_DASHBOARD", "http://127.0.0.1:1")
	t.Setenv("PEERAGENT_TEST_HELPER_MAIN", "1")
	t.Setenv("PEERAGENT_SCOPE", "best-effort")

	binDir := filepath.Join(root, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	waitDir := filepath.Join(root, "waits", "w-e2e")
	if err := os.MkdirAll(waitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(waitDir, "wait.json"), []byte(`{"revision":1,"step":"test"}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	heavyEnded := filepath.Join(root, "heavy-123-ended")
	reportFile := filepath.Join(root, "handoff.md")
	promptLog := filepath.Join(root, "resumed-prompt.txt")
	turnCounter := filepath.Join(root, "turns.log")

	// Fake heavy script: 123 stays queued until heavyEnded exists.
	heavyScript := `#!/bin/sh
[ "$1" = wait ] || exit 2
if [ -f "` + heavyEnded + `" ]; then
  echo '{"handles":[{"handle":"123","job":123,"job_id":"id123","state":"succeeded","verdict":"ended","exit":0}]}'
  exit 0
fi
echo '{"handles":[{"handle":"123","job":123,"job_id":"id123","state":"queued"}]}'
exit 82
`
	if err := os.WriteFile(filepath.Join(binDir, "heavy"), []byte(heavyScript), 0o755); err != nil {
		t.Fatal(err)
	}

	// Fake codex script:
	// - Turn 1 (no "resume" in args): parks on heavy:123 and wait:<waitDir>, ends turn.
	// - Turn 2 ("resume" in args): records prompt, writes report, calls finish --report, ends turn.
	codexScript := `#!/bin/sh
set -eu
echo "turn" >> "` + turnCounter + `"
echo '{"type":"thread.started","thread_id":"e2e-session-1"}'
prompt=$(cat)
case " $* " in
  *" resume "*)
    printf '%s' "$prompt" > "` + promptLog + `"
    printf 'Item: e2e\nAll clear.\n' > "` + reportFile + `"
    "` + os.Args[0] + `" finish --report "` + reportFile + `" >&2
    echo '{"type":"item.completed","item":{"type":"agent_message","text":"finished e2e"}}'
    ;;
  *)
    "` + os.Args[0] + `" park heavy:123 "wait:` + waitDir + `" >&2
    echo '{"type":"item.completed","item":{"type":"agent_message","text":"parked on heavy and wait"}}'
    ;;
esac
`
	if err := os.WriteFile(filepath.Join(binDir, "codex"), []byte(codexScript), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	// Launch from a short-lived subshell that exits immediately (simulating a
	// launching session that ends right after launching).
	launchCmd := exec.Command("/bin/sh", "-c", `"$1" --async --agent codex --model astra --returns handoff --cwd "$2" -- "start work"`, "--", os.Args[0], root)
	launchOut, err := launchCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("launch: %v\n%s", err, launchOut)
	}
	launched := decodeResult(t, launchOut)
	jobID := launched.Metadata.JobID
	unit := app.FollowerUnitName(jobID)
	if launched.Metadata.FollowerUnit != unit {
		t.Fatalf("expected follower unit %q, got %q", unit, launched.Metadata.FollowerUnit)
	}
	t.Cleanup(func() {
		_ = exec.Command("systemctl", "--user", "stop", unit).Run()
		_ = exec.Command("systemctl", "--user", "reset-failed", unit).Run()
	})
	cleanupAsyncJob(t, root, jobID)

	// Wait until Turn 1 has parked and the systemd user service is following it.
	store := jobs.NewStore(root)
	var killed int
	deadline := time.Now().Add(20 * time.Second)
	for {
		job, err := store.Load(jobID)
		if err == nil && job.TurnEnd != nil && job.TurnEnd.Kind == jobs.TurnSuspended {
			followers := jobs.FollowersIn(filepath.Dir(job.LogPath))
			if len(followers) == 1 && followers[0].Unit == unit {
				// The launcher has gone and no shell listener exists to take
				// over. Kill only this test job's registered service process.
				pid := followers[0].PID
				if killed == 0 {
					proc, err := os.FindProcess(pid)
					if err != nil {
						t.Fatal(err)
					}
					if err := proc.Kill(); err != nil {
						t.Fatal(err)
					}
					killed = pid
				} else if pid != killed {
					break
				}
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("turn 1 never parked with service follower %s", unit)
		}
		time.Sleep(100 * time.Millisecond)
	}

	// Start a `peeragent wait` by hand beside the service; it must only listen
	// and must not add a second follower record.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	waitCmd := exec.CommandContext(ctx, os.Args[0], "wait", jobID, "--cwd", root)
	var waitOut, waitErr strings.Builder
	waitCmd.Stdout, waitCmd.Stderr = &waitOut, &waitErr
	if err := waitCmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if waitCmd.ProcessState == nil {
			_ = waitCmd.Process.Kill()
			_ = waitCmd.Wait()
		}
	}()

	// Control: heavy 123 ends while the wait folder's answer is still missing.
	// The turn must stay parked and the listening wait must not disturb it.
	if err := os.WriteFile(heavyEnded, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2500 * time.Millisecond)
	if claim, err := store.ReadResumeClaim(jobID); err != nil || claim != nil {
		t.Fatalf("resumed while wait result was missing: claim=%+v err=%v", claim, err)
	}
	turn1, _ := store.Load(jobID)
	if followers := jobs.FollowersIn(filepath.Dir(turn1.LogPath)); len(followers) != 1 || followers[0].Unit != unit {
		t.Fatalf("manual peeragent wait modified followers: %+v", followers)
	}

	// Write the wait result for revision 1. The user service resumes Turn 1
	// once with both reasons, Turn 2 hands back its report, and the listening
	// `peeragent wait` exits 0 with that report.
	if err := os.MkdirAll(filepath.Join(waitDir, "1"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(waitDir, "1", "result"), []byte(`{"state":"true","lines":["answer/ship: yes (rev1)"]}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := waitCmd.Wait(); err != nil {
		t.Fatalf("peeragent wait exited %v\nstdout:\n%s\nstderr:\n%s", err, waitOut.String(), waitErr.String())
	}
	if !strings.Contains(waitErr.String(), "followed by "+unit+"; listening") {
		t.Fatalf("expected listening message in stderr, got:\n%s", waitErr.String())
	}
	final := decodeResult(t, []byte(waitOut.String()))
	if final.TurnEnd == nil || final.TurnEnd.Kind != jobs.TurnFinished || final.TurnEnd.Report == nil || !strings.Contains(final.TurnEnd.Report.Text, "All clear.") {
		t.Fatalf("unexpected final hand-off: %+v", final.TurnEnd)
	}
	promptBytes, err := os.ReadFile(promptLog)
	if err != nil {
		t.Fatal(err)
	}
	prompt := string(promptBytes)
	for _, want := range []string{
		"#123 ended: succeeded",
		"answer/ship: yes (rev1)",
		"Where two messages disagree, the later one holds.",
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("resumed prompt missing %q:\n%s", want, prompt)
		}
	}
	turnsData, err := os.ReadFile(turnCounter)
	if err != nil {
		t.Fatal(err)
	}
	if lines := strings.Split(strings.TrimSpace(string(turnsData)), "\n"); len(lines) != 2 {
		t.Fatalf("expected exactly 2 turns (launch + 1 resume), got %d:\n%s", len(lines), turnsData)
	}

	// Service exits cleanly once the report is handed back.
	stopDeadline := time.Now().Add(10 * time.Second)
	for {
		out, _ := exec.Command("systemctl", "--user", "is-active", unit).Output()
		state := strings.TrimSpace(string(out))
		if state != "active" && state != "activating" {
			break
		}
		if time.Now().After(stopDeadline) {
			t.Fatalf("follower service %s stayed %s after report", unit, state)
		}
		time.Sleep(100 * time.Millisecond)
	}
}
