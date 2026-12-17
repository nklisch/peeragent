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
		record = indexedJobStatus(reconcileIndexedWorker(entry, false))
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
				record := indexedJobStatus(reconcileIndexedWorker(entry, true))
				record.LookupWarning = req.LookupWarning
				return record, true, nil
			}
			if skipMissing {
				return result.JobStatus{}, false, nil
			}
		}
		return result.JobStatus{}, false, fmt.Errorf("load async job %q: %w", req.JobID, err)
	}
	// Once job.json is read, the row is the job's own: a later read that
	// fails in a listing leaves the row, saying what could not be read.
	record := baseJobStatus(req, job)
	stop := func(what string, err error) (result.JobStatus, bool, error) {
		if !skipMissing || ctx.Err() != nil {
			return result.JobStatus{}, false, fmt.Errorf("read job %s %s: %w", job.ID, what, err)
		}
		record.ReadError = fmt.Sprintf("%s: %v", what, err)
		return record, true, nil
	}
	reconciled, err := reconcileWorker(jobs.NewStore(req.CWD), job)
	if err != nil {
		return stop("worker", err)
	}
	job = reconciled
	record = baseJobStatus(req, job)
	head, known := heads[req.CWD]
	if !known {
		out, err := exec.CommandContext(ctx, "git", "-C", req.CWD, "rev-parse", "--verify", "HEAD").Output()
		if err == nil {
			head = strings.TrimSpace(string(out))
		}
		heads[req.CWD] = head
	}
	record.HeadCommit = head
	progress, err := jobs.ReadProgress(job.LogPath)
	if err != nil {
		return stop("progress", err)
	}
	record.LastEventAt, record.LastMessage = progress.At, progress.LastMessage
	poolStop := false
	if jobs.IsTerminalStatus(job.Status) {
		finishedAt := job.UpdatedAt
		record.FinishedAt = &finishedAt
		stored, exists, err := readStoredResult(job.ResultPath)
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
	if end, err := jobs.NewStore(req.CWD).DeriveTurnEnd(job); err != nil {
		return stop("turn end", err)
	} else if end != nil {
		record.TurnEnd = end.Kind
	}
	if claim, err := jobs.NewStore(req.CWD).ReadResumeClaim(job.ID); err != nil {
		return stop("resume claim", err)
	} else if claim != nil {
		record.ResumedBy = claim.Job
	} else if record.TurnEnd == jobs.TurnSuspended {
		// A session that went on without the claim resumed the turn by hand.
		next, err := continuedBy(job)
		if err != nil {
			return stop("session", err)
		}
		if next != nil {
			record.ResumedBy = next.ID
		}
	}
	mailbox, err := jobs.MailboxSnapshot(ctx, jobs.NewStore(req.CWD), job.ID)
	if err != nil {
		return stop("mailbox", err)
	}
	support, err := jobs.NewStore(req.CWD).MessagingSupport(job, mailbox)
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
