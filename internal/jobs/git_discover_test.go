package jobs

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDiscoverGitCheckoutAndHeadWithoutSpawningGit(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("PEERAGENT_STATE_DIR", filepath.Join(root, "state"))

	git := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v in %s: %v\n%s", args, dir, err, out)
		}
		return strings.TrimSpace(string(out))
	}

	repo := filepath.Join(root, "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	git(repo, "init", "--quiet")
	git(repo, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "-c", "commit.gpgsign=false", "commit", "--quiet", "--allow-empty", "-m", "init")
	repoHead := git(repo, "rev-parse", "--verify", "HEAD")

	nested := filepath.Join(repo, "a", "b")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}

	worktree := filepath.Join(root, "wt")
	git(repo, "worktree", "add", "--quiet", "--detach", worktree)
	wtNested := filepath.Join(worktree, "sub")
	if err := os.MkdirAll(wtNested, 0o755); err != nil {
		t.Fatal(err)
	}

	// Also test packed-refs resolution on a branch ref.
	packedWT := filepath.Join(root, "wt-packed")
	git(repo, "worktree", "add", "--quiet", "-b", "packed-branch", packedWT)
	git(repo, "pack-refs", "--all")
	packedHead := git(packedWT, "rev-parse", "--verify", "HEAD")

	// Capture git rev-parse ground truth while git is still on PATH.
	dirs := []string{repo, nested, worktree, wtNested, packedWT}
	wantCheckout := make(map[string]gitCheckout, len(dirs))
	wantHead := map[string]string{
		repo:     repoHead,
		nested:   repoHead,
		worktree: repoHead,
		wtNested: repoHead,
		packedWT: packedHead,
	}
	for _, d := range dirs {
		c, ok := discoverGitCheckoutExec(d)
		if !ok {
			t.Fatalf("git rev-parse failed for %s", d)
		}
		wantCheckout[d] = c
	}

	// Non-git folder and removed worktree with records.
	nonGit := filepath.Join(root, "nongit")
	if err := os.MkdirAll(nonGit, 0o755); err != nil {
		t.Fatal(err)
	}
	removedWT := filepath.Join(root, "wt-removed")
	git(repo, "worktree", "add", "--quiet", "--detach", removedWT)
	removedJob, err := NewStore(removedWT).Create(removedWT, ExecSpec{Agent: "codex"}, "task")
	if err != nil {
		t.Fatal(err)
	}
	git(repo, "worktree", "remove", removedWT)

	// Bare repo must still resolve via git fallback (checked before clearing PATH).
	bare := filepath.Join(root, "bare.git")
	git(root, "init", "--quiet", "--bare", bare)
	if got, ok := discoverGitCheckout(bare); !ok || got.gitDir != bare {
		t.Fatalf("bare repo discovery: ok=%v %+v", ok, got)
	}

	// Clear PATH so any accidental exec.Command("git", ...) would fail.
	emptyBin := t.TempDir()
	t.Setenv("PATH", emptyBin)

	ctx := context.Background()
	for _, d := range dirs {
		got, ok := discoverGitCheckout(d)
		if !ok || got != wantCheckout[d] {
			t.Fatalf("discoverGitCheckout(%s) = (%+v, %v), want (%+v, true)", d, got, ok, wantCheckout[d])
		}
		st := NewStore(d)
		if head := st.HeadCommit(ctx, d); head != wantHead[d] {
			t.Fatalf("HeadCommit(%s) = %q, want %q", d, head, wantHead[d])
		}
	}

	if _, ok := discoverGitCheckout(nonGit); ok {
		t.Fatalf("non-git folder unexpectedly matched git")
	}
	if head := NewStore(nonGit).HeadCommit(ctx, nonGit); head != "" {
		t.Fatalf("non-git HeadCommit = %q, want empty", head)
	}

	resolver := NewStoreResolver()
	removedStore := resolver.Store(removedWT)
	if head := removedStore.HeadCommit(ctx, removedWT); head != "" {
		t.Fatalf("removed worktree HeadCommit = %q, want empty", head)
	}
	if loaded, err := removedStore.Load(removedJob.ID); err != nil || loaded.ID != removedJob.ID {
		t.Fatalf("removed worktree load without git: %#v %v", loaded, err)
	}

	// A missing directory with no bucket in records resolves to an absent store.
	neverExisted := filepath.Join(root, "never-existed", "deep")
	if ids, err := resolver.Store(neverExisted).ListIDs(); err != nil || len(ids) != 0 {
		t.Fatalf("absent store ListIDs = %v, %v", ids, err)
	}
}

func TestParallelIndexedJobsAndRemovedWorktrees(t *testing.T) {
	state := t.TempDir()
	t.Setenv("PEERAGENT_STATE_DIR", state)

	// Write enough indexed entries to exercise the parallel worker pool (>= 32).
	const total = 48
	cwd := t.TempDir()
	for i := 0; i < total; i++ {
		id := fmt.Sprintf("20261218T0000%02dZ-%08x", i%60, i+1)
		if _, err := WriteIndexedJob(IndexedJob{
			ID:        id,
			Agent:     "codex",
			Model:     "gpt-6.3-astra",
			CWD:       cwd,
			Status:    StatusComplete,
			StartedAt: time.Now().UTC(),
		}); err != nil {
			t.Fatal(err)
		}
	}
	entries, err := IndexedJobs()
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != total {
		t.Fatalf("IndexedJobs() returned %d entries, want %d", len(entries), total)
	}

	// Verify VisitUnindexedArchives skips already-indexed archives and still visits unindexed ones.
	indexedID := entries[0].ID
	if err := ArchiveResult(indexedID, []byte(`{"status":"success"}`)); err != nil {
		t.Fatal(err)
	}
	unindexedID := "20261218T120000Z-deadbeef"
	if err := ArchiveResult(unindexedID, []byte(`{"status":"success","metadata":{"job_id":"20261218T120000Z-deadbeef"}}`)); err != nil {
		t.Fatal(err)
	}
	visited := 0
	if err := VisitUnindexedArchives(entries, func(data []byte, _ time.Time) error {
		visited++
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if visited != 1 {
		t.Fatalf("VisitUnindexedArchives visited %d files, want 1", visited)
	}

	// Exercise parallel RemovedWorktrees (>= 16 entries).
	recordsDir, err := recordsRoot()
	if err != nil {
		t.Fatal(err)
	}
	store := Store{records: recordsDir, commonDir: filepath.Join(state, "common.git")}
	worktreeDir := store.worktreeIndex()
	existingCount, removedCount := 0, 0
	for i := 0; i < 24; i++ {
		dir := filepath.Join(state, fmt.Sprintf("wt-%02d", i))
		if i%2 == 0 {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			existingCount++
		} else {
			removedCount++
		}
		if err := writeIndexFile(filepath.Join(worktreeDir, checkoutKey(dir)), []byte(dir)); err != nil {
			t.Fatal(err)
		}
	}
	removed, err := store.RemovedWorktrees()
	if err != nil {
		t.Fatal(err)
	}
	if len(removed) != removedCount {
		t.Fatalf("RemovedWorktrees() returned %d (existing=%d), want %d", len(removed), existingCount, removedCount)
	}
}
