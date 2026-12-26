package app

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/nklisch/peeragent/internal/jobs"
	"github.com/nklisch/peeragent/internal/result"
)

func TestListJobsAndJobRecordRunWithoutGitSubprocess(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("PEERAGENT_STATE_DIR", filepath.Join(root, "state"))

	git := func(dir string, args ...string) {
		t.Helper()
		out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}

	repo := filepath.Join(root, "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	git(repo, "init", "--quiet")
	git(repo, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "-c", "commit.gpgsign=false", "commit", "--quiet", "--allow-empty", "-m", "init")
	headOut, err := exec.Command("git", "-C", repo, "rev-parse", "--verify", "HEAD").Output()
	if err != nil {
		t.Fatal(err)
	}
	wantHead := string(headOut[:len(headOut)-1])

	wt := filepath.Join(root, "wt")
	git(repo, "worktree", "add", "--quiet", "--detach", wt)

	// Create 20 live jobs across repo and wt, plus 40 indexed-only removed-worktree jobs.
	repoStore := jobs.NewStore(repo)
	wtStore := jobs.NewStore(wt)
	var firstID string
	for i := 0; i < 20; i++ {
		st, dir := repoStore, repo
		if i%2 == 1 {
			st, dir = wtStore, wt
		}
		job, err := st.Create(dir, testJobSpec(), "work")
		if err != nil {
			t.Fatal(err)
		}
		if firstID == "" {
			firstID = job.ID
		}
		if err := FinishJob(st, job, result.Result{Status: result.StatusSuccess, Summary: fmt.Sprintf("done %d", i)}); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 40; i++ {
		id := fmt.Sprintf("20261217T0000%02dZ-%08x", i%60, i+100)
		missingDir := filepath.Join(root, fmt.Sprintf("gone-wt-%02d", i))
		finished := time.Now().UTC()
		if _, err := jobs.WriteIndexedJob(jobs.IndexedJob{
			ID:         id,
			Agent:      "codex",
			Model:      "gpt-6.3-astra",
			CWD:        missingDir,
			Status:     jobs.StatusComplete,
			Summary:    fmt.Sprintf("indexed %d", i),
			StartedAt:  finished.Add(-time.Minute),
			FinishedAt: &finished,
		}); err != nil {
			t.Fatal(err)
		}
	}

	// A worktree removed later, its job kept: the main checkout lists it, the worktree beside it does not.
	gone := filepath.Join(root, "gone")
	git(repo, "worktree", "add", "--quiet", "--detach", gone)
	goneStore := jobs.NewStore(gone)
	goneJob, err := goneStore.Create(gone, testJobSpec(), "work")
	if err != nil {
		t.Fatal(err)
	}
	if err := FinishJob(goneStore, goneJob, result.Result{Status: result.StatusSuccess, Summary: "gone"}); err != nil {
		t.Fatal(err)
	}
	git(repo, "worktree", "remove", "--force", gone)

	// Clear PATH to guarantee neither ListJobs nor JobRecord spawns git.
	t.Setenv("PATH", t.TempDir())

	svc := NewService(Options{})
	ctx := context.Background()

	wtRows, err := svc.ListJobs(ctx, wt, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(wtRows) != 10 {
		t.Fatalf("ListJobs(wt, false) = %d rows, want 10", len(wtRows))
	}
	for _, row := range wtRows {
		if row.HeadCommit != wantHead {
			t.Fatalf("row %s HeadCommit = %q, want %q", row.JobID, row.HeadCommit, wantHead)
		}
		if row.ReadError != "" {
			t.Fatalf("unexpected ReadError on %s: %s", row.JobID, row.ReadError)
		}
	}

	repoRows, err := svc.ListJobs(ctx, repo, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(repoRows) != 11 {
		t.Fatalf("ListJobs(repo, false) = %d rows, want its 10 and the removed worktree's", len(repoRows))
	}

	allRows, err := svc.ListJobs(ctx, wt, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(allRows) != 61 {
		t.Fatalf("ListJobs(wt, true) = %d rows, want 61", len(allRows))
	}
	indexedOnlyCount, liveCount := 0, 0
	for _, row := range allRows {
		if row.IndexedOnly {
			indexedOnlyCount++
		} else {
			liveCount++
			if row.HeadCommit != wantHead && row.JobID != goneJob.ID {
				t.Fatalf("live row %s HeadCommit = %q, want %q", row.JobID, row.HeadCommit, wantHead)
			}
		}
	}
	if liveCount != 21 || indexedOnlyCount != 40 {
		t.Fatalf("got live=%d indexedOnly=%d, want 21/40", liveCount, indexedOnlyCount)
	}

	// Single-job record and duplicate-ID JobStatuses also work without git.
	rec, err := svc.JobRecord(ctx, JobRequest{JobID: firstID})
	if err != nil || rec.Status != result.StatusSuccess {
		t.Fatalf("JobRecord(%s) = %#v %v", firstID, rec, err)
	}
	dupRows, err := svc.JobStatuses(ctx, []JobRequest{{CWD: repo, JobID: firstID}, {CWD: repo, JobID: firstID}})
	if err != nil || len(dupRows) != 2 || dupRows[0].JobID != firstID || dupRows[1].JobID != firstID {
		t.Fatalf("duplicate JobStatuses: %#v %v", dupRows, err)
	}
}

func TestListJobsAllFollowsSymlinkedJobDirectory(t *testing.T) {
	state := t.TempDir()
	t.Setenv("PEERAGENT_STATE_DIR", state)
	cwd := t.TempDir()
	target := t.TempDir()

	// Create a job in a target directory and symlink it into legacy .peeragent/jobs.
	targetStore := jobs.Store{Root: target}
	job, err := targetStore.Create(cwd, testJobSpec(), "work")
	if err != nil {
		t.Fatal(err)
	}
	if err := FinishJob(targetStore, job, result.Result{Status: result.StatusSuccess, Summary: "via symlink"}); err != nil {
		t.Fatal(err)
	}
	legacyJobs := filepath.Join(cwd, ".peeragent", "jobs")
	if err := os.MkdirAll(legacyJobs, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(target, job.ID), filepath.Join(legacyJobs, job.ID)); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}

	rows, err := NewService(Options{}).ListJobs(context.Background(), cwd, true)
	if err != nil || len(rows) != 1 {
		t.Fatalf("ListJobs(all) with symlinked job: %#v %v", rows, err)
	}
	if rows[0].JobID != job.ID || rows[0].IndexedOnly || rows[0].Summary != "via symlink" {
		t.Fatalf("symlinked job fell back to indexed-only: %#v", rows[0])
	}
}
