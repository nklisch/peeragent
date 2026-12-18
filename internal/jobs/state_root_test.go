package jobs

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A test that sets no state root gets a private temporary one, never the
// user's: jobs, indexes and lock files it writes stay out of the real root.
func TestTestsNeverReachTheRealStateRoot(t *testing.T) {
	t.Setenv("PEERAGENT_STATE_DIR", "")
	root, err := stateRoot()
	if err != nil {
		t.Fatal(err)
	}
	if base, err := os.UserCacheDir(); err == nil && filepath.Clean(root) == filepath.Join(base, "peeragent") {
		t.Fatalf("a test reached the real state root %s", root)
	}
	if !strings.HasPrefix(root, filepath.Clean(os.TempDir())) {
		t.Fatalf("isolated root %s is outside the temporary folder", root)
	}
	dir := t.TempDir()
	job, err := NewStore(dir).Create(dir, ExecSpec{Agent: "codex"}, "fixture")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(job.LogPath, root) {
		t.Fatalf("a fixture job landed outside the isolated root: %s", job.LogPath)
	}
	if err := WithMode(func(Selection) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(modeGuardPath(root)); err != nil {
		t.Fatalf("mode guard not in the isolated root: %v", err)
	}
}
