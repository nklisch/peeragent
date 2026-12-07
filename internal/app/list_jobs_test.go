package app

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nklisch/peeragent/internal/jobs"
	"github.com/nklisch/peeragent/internal/result"
)

func TestListJobsSkipsAbsentButReportsCorruptMetadata(t *testing.T) {
	cwd := t.TempDir()
	store := jobs.NewStore(cwd)
	job, err := store.Create(cwd, testJobSpec(), "work")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(filepath.Dir(job.LogPath), "job.json")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	service := NewService(Options{})
	records, err := service.ListJobs(context.Background(), cwd, false)
	if err != nil || len(records) != 0 {
		t.Fatalf("missing metadata: %#v %v", records, err)
	}
	if err := os.WriteFile(path, []byte("malformed"), 0600); err != nil {
		t.Fatal(err)
	}
	// Corrupt metadata is the job's own row, saying what could not be read.
	records, err = service.ListJobs(context.Background(), cwd, false)
	if err != nil || len(records) != 1 || records[0].JobID != job.ID || records[0].Status != result.StatusUnreadable || !strings.Contains(records[0].ReadError, "load async job") {
		t.Fatalf("corrupt metadata hidden: %#v %v", records, err)
	}
}
