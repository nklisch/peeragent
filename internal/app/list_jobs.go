package app

import (
	"context"
	"runtime"
	"sort"
	"sync"
	"sync/atomic"

	"github.com/nklisch/peeragent/internal/jobs"
	"github.com/nklisch/peeragent/internal/result"
	"github.com/nklisch/peeragent/internal/version"
)

func listWorkerCount(n int) int {
	limit := runtime.GOMAXPROCS(0) * 2
	if limit < 8 {
		limit = 8
	}
	if limit > 32 {
		limit = 32
	}
	if n < limit {
		return n
	}
	return limit
}

// ListJobs includes all lifecycle states, newest first. --all broadens directory
// scope using the per-user index; it does not crawl unrelated filesystem trees.
// The jobs of a repository's removed worktrees list with its main checkout: a
// linked worktree reads its own alone, however many were removed beside it.
func (s *Service) ListJobs(ctx context.Context, cwd string, all bool) ([]result.JobStatus, error) {
	resolver := jobs.NewStoreResolver()
	dirs := []string{cwd}
	if store := resolver.Store(cwd); all || !store.Linked() {
		removed, err := store.RemovedWorktrees()
		if err != nil {
			return nil, err
		}
		dirs = append(dirs, removed...)
	}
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
	seen := make(map[string]bool, len(dirs))
	uniqueDirs := make([]string, 0, len(dirs))
	for _, dir := range dirs {
		if !seen[dir] {
			seen[dir] = true
			uniqueDirs = append(uniqueDirs, dir)
		}
	}
	type dirScan struct {
		ids      []string
		symlinks []string
		err      error
	}
	scanned := make([]dirScan, len(uniqueDirs))
	if len(uniqueDirs) < 8 {
		for i, dir := range uniqueDirs {
			ids, symlinks, err := resolver.Store(dir).ListIDsWithSymlinks()
			scanned[i] = dirScan{ids: ids, symlinks: symlinks, err: err}
		}
	} else {
		workers := listWorkerCount(len(uniqueDirs))
		var next atomic.Int64
		var wg sync.WaitGroup
		for w := 0; w < workers; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					idx := int(next.Add(1) - 1)
					if idx >= len(uniqueDirs) {
						return
					}
					ids, symlinks, err := resolver.Store(uniqueDirs[idx]).ListIDsWithSymlinks()
					scanned[idx] = dirScan{ids: ids, symlinks: symlinks, err: err}
				}
			}()
		}
		wg.Wait()
	}
	seenJobs := make(map[string]bool, len(requests))
	listOK := make(map[string]bool, len(uniqueDirs))
	onDisk := map[string]bool{}
	var unreadable []result.JobStatus
	for _, req := range requests {
		seenJobs[req.JobID] = true
	}
	for i, dir := range uniqueDirs {
		if scanned[i].err != nil {
			// A folder whose jobs cannot be listed is one row; the rest list.
			unreadable = append(unreadable, result.JobStatus{Version: version.Version, CWD: dir, Status: result.StatusUnreadable, ReadError: scanned[i].err.Error()})
			continue
		}
		listOK[dir] = true
		for _, id := range scanned[i].symlinks {
			onDisk[id] = true
		}
		for _, id := range scanned[i].ids {
			onDisk[id] = true
			req := JobRequest{CWD: dir, JobID: id}
			if !seenJobs[id] {
				requests = append(requests, req)
				seenJobs[req.JobID] = true
			}
		}
	}
	records, err := s.jobStatusesWithResolver(ctx, requests, statusListing, metadata, resolver, listOK, onDisk)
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
