//go:build unix

package app

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nklisch/peeragent/internal/input"
	"github.com/nklisch/peeragent/internal/jobs"
	"github.com/nklisch/peeragent/internal/result"
)

// A listing shows a job it cannot read as one row saying what could not be
// read (its indexed state where the index has one), and a folder whose jobs
// cannot be listed as one row, and lists the rest.
func TestAnUnreadableJobIsOneRowOfTheListing(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("permissions do not bind root")
	}
	t.Setenv("PEERAGENT_STATE_DIR", t.TempDir())
	cwd, closed := t.TempDir(), t.TempDir()
	service := NewService(Options{Launcher: &fakeLauncher{}, Executable: func() (string, error) { return "fake", nil }})
	launch := func(dir string) string {
		started, err := service.Launch(context.Background(), normalizedDelegation(t, input.Delegation{Agent: "codex", CWD: dir, TaskText: "work", Model: "astra", Effort: "xhigh"}))
		if err != nil {
			t.Fatal(err)
		}
		id := started.Metadata.JobID
		store := jobs.NewStore(dir)
		job, err := store.Load(id)
		if err != nil {
			t.Fatal(err)
		}
		if err := FinishJob(store, job, result.Result{Status: result.StatusSuccess, Summary: "done"}); err != nil {
			t.Fatal(err)
		}
		return id
	}
	good, locked, hidden := launch(cwd), launch(cwd), launch(closed)
	folderOf := func(dir, id string) string {
		job, err := jobs.NewStore(dir).Load(id)
		if err != nil {
			t.Fatal(err)
		}
		return filepath.Dir(job.LogPath)
	}
	// The locked job's folder takes no lock file: its mailbox cannot be read.
	lockedDir := folderOf(cwd, locked)
	if err := os.Chmod(lockedDir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(lockedDir, 0o755) })
	closedRoot := filepath.Dir(folderOf(closed, hidden))
	if err := os.Chmod(closedRoot, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(closedRoot, 0o755) })

	records, err := service.ListJobs(context.Background(), cwd, true)
	if err != nil {
		t.Fatalf("one unreadable job failed the listing: %v", err)
	}
	rows := map[string]result.JobStatus{}
	for _, row := range records {
		key := row.JobID
		if key == "" {
			key = row.CWD
		}
		rows[key] = row
	}
	if row := rows[good]; row.Status != result.StatusSuccess || row.ReadError != "" {
		t.Fatalf("readable job: %#v", row)
	}
	if row := rows[locked]; row.Status != result.StatusSuccess || !strings.Contains(row.ReadError, "mailbox") || !strings.Contains(row.ReadError, "permission denied") {
		t.Fatalf("locked job: %#v", row)
	}
	if row := rows[closed]; row.Status != result.StatusUnreadable || !strings.Contains(row.ReadError, "permission denied") {
		t.Fatalf("closed folder: %#v", rows)
	}
	// The index still knows the hidden job: its row is the indexed state.
	if row := rows[hidden]; row.Status != result.StatusSuccess || !row.IndexedOnly || !strings.Contains(row.ReadError, "permission denied") {
		t.Fatalf("indexed job in a closed folder: %#v", row)
	}
	if text := result.FormatJobStatuses(records); !strings.Contains(text, "could not read: mailbox") || !strings.Contains(text, "folder "+closed) {
		t.Fatalf("text list hid the unreadable mailbox:\n%s", text)
	}
}
