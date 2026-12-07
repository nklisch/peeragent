package app

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os/exec"
	"strings"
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

// JobStatuses loads each job once and reads HEAD once per distinct directory.
// Missing git or a non-repository directory simply omits the optional commit.
func (s *Service) JobStatuses(ctx context.Context, requests []JobRequest) ([]result.JobStatus, error) {
	return s.jobStatuses(ctx, requests, false, nil)
}

// jobStatuses reads each job's status. A listing (skipMissing) skips jobs
// whose record is gone and shows a job it cannot read as one row saying what
// could not be read; a named set fails on either.
func (s *Service) jobStatuses(ctx context.Context, requests []JobRequest, skipMissing bool, indexed map[string]jobs.IndexedJob) ([]result.JobStatus, error) {
	records := make([]result.JobStatus, 0, len(requests))
	heads := map[string]string{}
	for _, raw := range requests {
		record, found, err := s.jobStatus(ctx, raw, skipMissing, indexed, heads)
		if err != nil {
			if !skipMissing || ctx.Err() != nil {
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

// unreadableJobStatus is a listed job whose record could not be read: its
// indexed state when the index has one, else only where it is.
func unreadableJobStatus(req JobRequest, indexed map[string]jobs.IndexedJob, err error) result.JobStatus {
	record := result.JobStatus{Version: version.Version, JobID: req.JobID, CWD: req.CWD, Status: result.StatusUnreadable}
	if entry, ok := indexed[req.JobID]; ok && sameJobDirectory(entry.CWD, req.CWD) {
		record = indexedJobStatus(reconcileIndexedWorker(entry))
	}
	record.ReadError = err.Error()
	return record
}

func (s *Service) jobStatus(ctx context.Context, raw JobRequest, skipMissing bool, indexed map[string]jobs.IndexedJob, heads map[string]string) (result.JobStatus, bool, error) {
	req, err := s.normalizeJobRequest(ctx, raw)
	if err != nil {
		return result.JobStatus{}, false, err
	}
	job, err := loadJobRequest(&req)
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
				record := indexedJobStatus(reconcileIndexedWorker(entry))
				record.LookupWarning = req.LookupWarning
				return record, true, nil
			}
			if skipMissing {
				return result.JobStatus{}, false, nil
			}
		}
		return result.JobStatus{}, false, fmt.Errorf("load async job %q: %w", req.JobID, err)
	}
	job, err = reconcileWorker(jobs.NewStore(req.CWD), job)
	if err != nil {
		return result.JobStatus{}, false, err
	}
	head, known := heads[req.CWD]
	if !known {
		out, err := exec.CommandContext(ctx, "git", "-C", req.CWD, "rev-parse", "--verify", "HEAD").Output()
		if err == nil {
			head = strings.TrimSpace(string(out))
		}
		heads[req.CWD] = head
	}
	progress, err := jobs.ReadProgress(job.LogPath)
	if err != nil {
		return result.JobStatus{}, false, fmt.Errorf("read job %s progress: %w", job.ID, err)
	}
	summary, failure, failureReason := "", "", ""
	poolStop := false
	var finishedAt *time.Time
	if jobs.IsTerminalStatus(job.Status) {
		finishedAt = &job.UpdatedAt
		stored, exists, err := readStoredResult(job.ResultPath)
		if err != nil {
			return result.JobStatus{}, false, err
		}
		if exists {
			failure, summary = stored.Failure, stored.Summary
			failureReason = stored.FailureReason
			poolStop = stored.Metadata.UsageScope != ""
			if stored.Metadata.FinishedAt != nil {
				finishedAt = stored.Metadata.FinishedAt
			}
		}
	}
	switch {
	case poolStop:
		// An account pool's stop keeps its own words.
	case job.Status == jobs.StatusCapacity:
		summary = result.CapacitySummary(job.Spec.Agent, job.Session())
	case job.Status == jobs.StatusOutputLimit:
		summary = result.OutputLimitSummary(job.Spec.Agent, job.Session())
	case job.Status == jobs.StatusAuthRequired || job.Status == jobs.StatusInterrupted:
		summary = result.RecoverySummary(job.Spec.Agent, ResultStatusFromJob(string(job.Status)), job.Session())
	}
	record := result.JobStatus{
		LookupWarning: req.LookupWarning,
		FinishedAt:    finishedAt,
		IndexWarning:  job.IndexWarning,
		Failure:       failure,
		FailureReason: failureReason,
		Version:       version.Version, Agent: job.Spec.Agent,
		KeepTerminalEnv: job.Spec.KeepTerminalEnv,
		LastEventAt:     progress.At, LastMessage: progress.LastMessage, Summary: summary,
		JobID: job.ID, CWD: req.CWD, Status: ResultStatusFromJob(string(job.Status)),
		Model: job.Spec.Model, Effort: job.Spec.Effort, AgentSession: job.Session(),
		StartedAt: job.CreatedAt, CapacityBackoff: !jobs.IsTerminalStatus(job.Status) && job.CapacityBackoffUntil != nil && time.Now().Before(*job.CapacityBackoffUntil),
		HeadCommit: head, FinalReceived: job.FinalReceived && !jobs.IsTerminalStatus(job.Status),
	}
	// The job itself was read: a mailbox that cannot be read leaves its row,
	// saying so, rather than the whole listing.
	mailbox, err := jobs.MailboxSnapshot(ctx, jobs.NewStore(req.CWD), job.ID)
	if err != nil {
		if !skipMissing || ctx.Err() != nil {
			return result.JobStatus{}, false, fmt.Errorf("read job %s mailbox: %w", job.ID, err)
		}
		record.ReadError = fmt.Sprintf("mailbox: %v", err)
		return record, true, nil
	}
	support, err := jobs.NewStore(req.CWD).MessagingSupport(job, mailbox)
	if err != nil {
		if !skipMissing || ctx.Err() != nil {
			return result.JobStatus{}, false, err
		}
		record.ReadError = fmt.Sprintf("messaging: %v", err)
		return record, true, nil
	}
	record.MessageStats = mailbox.Stats()
	record.MessagingEnabled, record.MessagingSource, record.MessagingWarning = support.Enabled, support.Source, support.Warning
	return record, true, nil
}
