package jobs

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Activation's process check reads a peeragent process's environment for
// PEERAGENT_STATE_DIR alone: a token beside it never reaches the check's
// output or the status that prints it.
func TestProcessCheckKeepsOnlyTheStateRoot(t *testing.T) {
	const token = "tok-SECRET-4f2a9c"
	dir := t.TempDir()
	root := filepath.Join(dir, "state")
	bin := filepath.Join(dir, "bin", "peeragent")
	if err := os.MkdirAll(filepath.Dir(bin), 0o755); err != nil {
		t.Fatal(err)
	}
	// An older binary: no protocol marker in its image.
	if err := os.WriteFile(bin, []byte("an older peeragent"), 0o755); err != nil {
		t.Fatal(err)
	}
	proc := filepath.Join(dir, "proc")
	add := func(pid string, env string) {
		p := filepath.Join(proc, pid)
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(bin, filepath.Join(p, "exe")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(dir, filepath.Join(p, "cwd")); err != nil {
			t.Fatal(err)
		}
		if env != "" {
			if err := os.WriteFile(filepath.Join(p, "environ"), []byte(env), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	add("4242", "CLAUDE_CODE_MESSAGING_TOKEN="+token+"\x00PEERAGENT_STATE_DIR="+root+"\x00API_KEY="+token+"\x00")
	add("4343", "PEERAGENT_STATE_DIR=/elsewhere\x00SECRET="+token+"\x00")
	add("4444", "") // environment unreadable
	out, err := olderWritersIn(proc, root)
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(out, "\n")
	if strings.Contains(joined, token) {
		t.Fatalf("a token reached the process check's output: %q", joined)
	}
	if !strings.Contains(joined, "pid 4242") || strings.Contains(joined, "pid 4343") || !strings.Contains(joined, "pid 4444 ") {
		t.Fatalf("older writers %q", joined)
	}
	status, _ := json.Marshal(CatalogStatus{OlderWriters: out, Problems: []string{joined}})
	if strings.Contains(string(status), token) {
		t.Fatalf("a token reached the status: %s", status)
	}
	if got := stateDirFromEnviron([]byte("A=" + token + "\x00PEERAGENT_STATE_DIR=/x\x00")); got != "/x" {
		t.Fatalf("state dir %q", got)
	}
}
