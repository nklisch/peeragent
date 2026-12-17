package app

import (
	"context"
	"sort"

	"github.com/nklisch/peeragent/internal/jobs"
	"github.com/nklisch/peeragent/internal/result"
	"github.com/nklisch/peeragent/internal/version"
)

// ListJobs includes all lifecycle states, newest first. --all broadens directory
// scope using the per-user index; it does not crawl unrelated filesystem trees.
func (s *Service) ListJobs(ctx context.Context, cwd string, all bool) ([]result.JobStatus, error) {
	removed, err := jobs.NewStore(cwd).RemovedWorktrees()
	if err != nil {
		return nil, err
	}
	dirs := append([]string{cwd}, removed...)
	var requests []JobRequest
	var indexed []jobs.IndexedJob
	metadata := map[string]jobs.IndexedJob{}
	if all {
		var err error
		indexed, err = jobs.IndexedJobs()
		if err != nil {
			return nil, err
		}
		imported, err := importArchivedJobMetadata(indexed)
		if err != nil {
			return nil, err
		}
		indexed = append(indexed, imported...)
		for _, entry := range indexed {
			dirs = append(dirs, entry.CWD)
			if entry.ID != "" {
				requests = append(requests, JobRequest{CWD: entry.CWD, JobID: entry.ID})
				metadata[entry.ID] = entry
			}
		}
	}
	seen := map[string]bool{}
	seenJobs := map[string]bool{}
	var unreadable []result.JobStatus
	for _, req := range requests {
		seenJobs[req.JobID] = true
	}
	for _, dir := range dirs {
		if seen[dir] {
			continue
		}
		seen[dir] = true
		store := jobs.NewStore(dir)
		ids, err := store.ListIDs()
		if err != nil {
			// A folder whose jobs cannot be listed is one row; the rest list.
			unreadable = append(unreadable, result.JobStatus{Version: version.Version, CWD: dir, Status: result.StatusUnreadable, ReadError: err.Error()})
			continue
		}
		for _, id := range ids {
			req := JobRequest{CWD: dir, JobID: id}
			if !seenJobs[id] {
				requests = append(requests, req)
				seenJobs[req.JobID] = true
			}
		}
	}
	records, err := s.jobStatuses(ctx, requests, true, metadata)
	if err != nil {
		return nil, err
	}
	records = append(records, unreadable...)
	sort.Slice(records, func(i, j int) bool {
		if records[i].StartedAt.Equal(records[j].StartedAt) {
			if records[i].JobID == records[j].JobID {
				return records[i].CWD < records[j].CWD
			}
			return records[i].JobID < records[j].JobID
		}
		return records[i].StartedAt.After(records[j].StartedAt)
	})
	return records, nil
}
