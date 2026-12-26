package app

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nklisch/peeragent/internal/jobs"
	"github.com/nklisch/peeragent/internal/result"
	"github.com/nklisch/peeragent/internal/version"
)

// ResolveJobs validates the whole wait set before any terminal result can win.
// The returned directories avoid repeated index lookup on each wait iteration.
func (s *Service) ResolveJobs(ctx context.Context, requests []JobRequest) ([]JobRequest, error) {
	resolved := make([]JobRequest, 0, len(requests))
	for _, raw := range requests {
		req, err := s.normalizeJobRequest(ctx, raw)
		if err != nil {
			return nil, err
		}
		if _, err := loadJobRequest(&req); err != nil {
			return nil, fmt.Errorf("load async job %q: %w", req.JobID, err)
		}
		resolved = append(resolved, req)
	}
	return resolved, nil
}

// statusMissing chooses how missing jobs are reported in a multi-job read.
type statusMissing int

const (
	// statusNamed is an explicit `--status JOB...` batch: every requested job
	// gets a row, with StatusNotFound or StatusUnreadable + ReadError when it
	// cannot be read, while the rest answer normally.
	statusNamed statusMissing = iota
	// statusListing is `--jobs` / `list --session`: vanished jobs are skipped
	// and unreadable jobs keep their own error row.
	statusListing
)

// JobStatuses loads each job once and reads HEAD once per distinct directory.
// Missing git or a non-repository directory simply omits the optional commit.
// A missing or unreadable job yields its own error row while the remaining
// jobs answer normally.
func (s *Service) JobStatuses(ctx context.Context, requests []JobRequest) ([]result.JobStatus, error) {
	return s.jobStatuses(ctx, requests, statusNamed, nil)
}

func (s *Service) jobStatuses(ctx context.Context, requests []JobRequest, mode statusMissing, indexed map[string]jobs.IndexedJob) ([]result.JobStatus, error) {
	return s.jobStatusesWithResolver(ctx, requests, mode, indexed, jobs.NewStoreResolver(), nil, nil)
}

type headCache struct {
	mu    sync.RWMutex
	heads map[string]string
}

func newHeadCache() *headCache {
	return &headCache{heads: map[string]string{}}
}

func (c *headCache) get(ctx context.Context, store jobs.Store, cwd string) string {
	key := store.GitDir()
	if key == "" {
		return ""
	}
	c.mu.RLock()
	head, ok := c.heads[key]
	c.mu.RUnlock()
	if ok {
		return head
	}
	head = store.HeadCommit(ctx, cwd)
	c.mu.Lock()
	c.heads[key] = head
	c.mu.Unlock()
	return head
}

func (s *Service) jobStatusesWithResolver(ctx context.Context, requests []JobRequest, mode statusMissing, indexed map[string]jobs.IndexedJob, resolver *jobs.StoreResolver, listOK, onDisk map[string]bool) ([]result.JobStatus, error) {
	heads := newHeadCache()
	if len(requests) <= 1 || hasDuplicateJobID(requests) {
		records := make([]result.JobStatus, 0, len(requests))
		for _, raw := range requests {
			record, found, err := s.jobStatus(ctx, raw, mode, indexed, heads, resolver, listOK, onDisk)
			if err != nil {
				if ctx.Err() != nil {
					return nil, err
				}
				records = append(records, unreadableJobStatus(raw, indexed, err))
				continue
			}
			if found {
				records = append(records, record)
			}
		}
		return records, nil
	}
	type slot struct {
		record result.JobStatus
		found  bool
		err    error
	}
	slots := make([]slot, len(requests))
	workers := listWorkerCount(len(requests))
	var next atomic.Int64
	var stopEarly atomic.Bool
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				if stopEarly.Load() {
					return
				}
				idx := int(next.Add(1) - 1)
				if idx >= len(requests) {
					return
				}
				rec, found, err := s.jobStatus(ctx, requests[idx], mode, indexed, heads, resolver, listOK, onDisk)
				slots[idx] = slot{record: rec, found: found, err: err}
				if err != nil && ctx.Err() != nil {
					stopEarly.Store(true)
				}
			}
		}()
	}
	wg.Wait()
	records := make([]result.JobStatus, 0, len(requests))
	for i, raw := range requests {
		if slots[i].err != nil {
			if ctx.Err() != nil {
				return nil, slots[i].err
			}
			records = append(records, unreadableJobStatus(raw, indexed, slots[i].err))
			continue
		}
		if slots[i].found {
			records = append(records, slots[i].record)
		}
	}
	return records, nil
}

func hasDuplicateJobID(requests []JobRequest) bool {
	seen := make(map[string]bool, len(requests))
	for _, r := range requests {
		if r.JobID != "" {
			if seen[r.JobID] {
				return true
			}
			seen[r.JobID] = true
		}
	}
	return false
}

// unreadableJobStatus is a job whose record could not be read: its indexed
// state when the index has one, not_found when absent, else unreadable.
func unreadableJobStatus(req JobRequest, indexed map[string]jobs.IndexedJob, err error) result.JobStatus {
	status := result.StatusUnreadable
	if errors.Is(err, fs.ErrNotExist) {
		status = result.StatusNotFound
	}
	record := result.JobStatus{Version: version.Version, JobID: req.JobID, CWD: req.CWD, Status: status}
	if entry, ok := indexed[req.JobID]; ok && sameJobDirectory(entry.CWD, req.CWD) {
		record = indexedJobStatus(reconcileIndexedWorker(entry, false))
	}
	record.ReadError = err.Error()
	return record
}

func (s *Service) jobStatus(ctx context.Context, raw JobRequest, mode statusMissing, indexed map[string]jobs.IndexedJob, heads *headCache, resolver *jobs.StoreResolver, listOK, onDisk map[string]bool) (result.JobStatus, bool, error) {
	req, err := s.normalizeJobRequest(ctx, raw)
	if err != nil {
		return result.JobStatus{}, false, err
	}
	// Fast path for listings: if ListIDs succeeded for req.CWD and did not
	// find req.JobID on disk, avoid re-probing missing directories and index files.
	if listOK != nil && listOK[req.CWD] && !onDisk[req.JobID] {
		if entry, ok := indexed[req.JobID]; ok && sameJobDirectory(entry.CWD, req.CWD) {
			record := indexedJobStatus(reconcileIndexedWorker(entry, true))
			record.LookupWarning = req.LookupWarning
			return record, true, nil
		}
		if mode == statusListing {
			return result.JobStatus{}, false, nil
		}
	}
	job, store, jobDir, err := loadJobRequestWithResolver(&req, resolver, indexed)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			entry, found := indexed[req.JobID]
			if indexed == nil {
				var indexErr error
				entry, found, indexErr = jobs.ReadIndexedJob(req.JobID)
				if indexErr != nil {
					return result.JobStatus{}, false, indexErr
				}
			}
			if found && sameJobDirectory(entry.CWD, req.CWD) {
				record := indexedJobStatus(reconcileIndexedWorker(entry, true))
				record.LookupWarning = req.LookupWarning
				return record, true, nil
			}
			if mode == statusListing {
				return result.JobStatus{}, false, nil
			}
		}
		return result.JobStatus{}, false, fmt.Errorf("load async job %q: %w", req.JobID, err)
	}
	// Once job.json is read, the row is the job's own: a later read that
	// fails leaves the row, saying what could not be read.
	jobStore := store.Pinned(jobDir)
	record := baseJobStatus(req, job)
	stop := func(what string, err error) (result.JobStatus, bool, error) {
		if ctx.Err() != nil {
			return result.JobStatus{}, false, fmt.Errorf("read job %s %s: %w", job.ID, what, err)
		}
		record.ReadError = fmt.Sprintf("%s: %v", what, err)
		return record, true, nil
	}
	reconciled, err := reconcileWorker(jobStore, job)
	if err != nil {
		return stop("worker", err)
	}
	job = reconciled
	record = baseJobStatus(req, job)
	record.HeadCommit = heads.get(ctx, store, req.CWD)
	progress, err := jobs.ReadProgress(job.LogPath)
	if err != nil {
		return stop("progress", err)
	}
	record.LastEventAt, record.LastMessage = progress.At, progress.LastMessage
	poolStop := false
	if jobs.IsTerminalStatus(job.Status) {
		finishedAt := job.UpdatedAt
		record.FinishedAt = &finishedAt
		stored, exists, err := readStoredResultSummary(job.ResultPath)
		if err != nil {
			return stop("result", err)
		}
		if exists {
			record.Failure, record.Summary = stored.Failure, stored.Summary
			record.FailureReason = stored.FailureReason
			poolStop = stored.Metadata.UsageScope != ""
			if stored.Metadata.FinishedAt != nil {
				record.FinishedAt = stored.Metadata.FinishedAt
			}
		}
	}
	switch {
	case poolStop:
		// An account pool's stop keeps its own words.
	case job.Status == jobs.StatusCapacity:
		record.Summary = result.CapacitySummary(job.Spec.Agent, job.Session())
	case job.Status == jobs.StatusOutputLimit:
		record.Summary = result.OutputLimitSummary(job.Spec.Agent, job.Session())
	case job.Status == jobs.StatusAuthRequired || job.Status == jobs.StatusInterrupted:
		record.Summary = result.RecoverySummary(job.Spec.Agent, ResultStatusFromJob(string(job.Status)), job.Session())
	}
	var parked *jobs.TurnEnd
	if end, err := jobStore.DeriveTurnEnd(job); err != nil {
		return stop("turn end", err)
	} else if end != nil {
		record.TurnEnd = end.Kind
		parked = end
	}
	if record.TurnEnd == jobs.TurnSuspended {
		cont, err := jobStore.FindContinuation(job, sessionRefs)
		if err != nil {
			return stop("continuation", err)
		}
		record.ResumedBy, err = startedContinuation(cont)
		if err != nil {
			return stop("resumed job", err)
		}
		if record.ResumedBy == "" {
			followers := jobs.FollowersIn(filepath.Dir(job.LogPath))
			record.Followers, record.WaitsOn = &followers, waitsOn(parked)
		}
	}
	mailbox, err := jobs.MailboxSnapshot(ctx, jobStore, job.ID)
	if err != nil {
		return stop("mailbox", err)
	}
	support, err := jobStore.MessagingSupport(job, mailbox)
	if err != nil {
		return stop("messaging", err)
	}
	record.MessageStats = mailbox.Stats()
	record.MessagingEnabled, record.MessagingSource, record.MessagingWarning = support.Enabled, support.Source, support.Warning
	return record, true, nil
}

// baseJobStatus is the row job.json alone gives.
func baseJobStatus(req JobRequest, job jobs.Job) result.JobStatus {
	return result.JobStatus{
		LookupWarning: req.LookupWarning, IndexWarning: job.IndexWarning,
		Version: version.Version, Agent: job.Spec.Agent, KeepTerminalEnv: job.Spec.KeepTerminalEnv,
		JobID: job.ID, CWD: req.CWD, Status: ResultStatusFromJob(string(job.Status)),
		Model: job.Spec.Model, Effort: job.Spec.Effort, AgentSession: job.Session(), StartedAt: job.CreatedAt,
		CapacityBackoff: !jobs.IsTerminalStatus(job.Status) && job.CapacityBackoffUntil != nil && time.Now().Before(*job.CapacityBackoffUntil),
		FinalReceived:   job.FinalReceived && !jobs.IsTerminalStatus(job.Status),
	}
}
