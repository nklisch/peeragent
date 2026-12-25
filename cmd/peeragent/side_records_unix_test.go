//go:build !windows

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nklisch/peeragent/internal/jobs"
	"github.com/nklisch/peeragent/internal/result"
)

// A resumed turn whose messages cannot be settled at its end still hands back
// what it did.
func TestAFinishedTurnOutlivesItsUnsettledInbox(t *testing.T) {
	cwd := t.TempDir()
	bin := filepath.Join(cwd, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	script := `#!/bin/sh
cat > /dev/null
for f in "$PEERAGENT_JOB_DIR"/inbox-attempts/*; do echo "{" > "$f"; done
echo '{"type":"thread.started","thread_id":"kept-session"}'
echo '{"type":"turn.started"}'
echo '{"type":"item.completed","item":{"type":"agent_message","text":"the work is done"}}'
echo '{"type":"turn.completed","usage":{}}'
`
	if err := os.WriteFile(filepath.Join(bin, "codex"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("PEERAGENT_TEST_HELPER_MAIN", "1")
	store := jobs.NewStore(cwd)
	earlier, err := store.Create(cwd, jobs.ExecSpec{Agent: "codex", Model: "terra", Resume: "kept-session"}, "work")
	if err != nil {
		t.Fatal(err)
	}
	earlier.Status = jobs.StatusComplete
	if err := store.Save(earlier); err != nil {
		t.Fatal(err)
	}
	launched := cliResult(t, cwd, "--agent", "codex", "--model", "terra", "--cwd", cwd, "--resume", "kept-session", "--async", "go on")
	out, err := exec.Command(os.Args[0], "--wait", launched.Metadata.JobID, "--cwd", cwd).CombinedOutput()
	if err != nil {
		t.Fatalf("wait: %v\n%s", err, out)
	}
	got := decodeResult(t, out)
	if got.Status != result.StatusSuccess || got.FinalMessage == nil || *got.FinalMessage != "the work is done" || !strings.Contains(got.Metadata.RecordWarning, "messages") {
		t.Fatalf("result %#v warning %q", got, got.Metadata.RecordWarning)
	}
}
