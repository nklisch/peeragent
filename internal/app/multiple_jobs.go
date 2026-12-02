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

func (s *Service) jobStatuses(ctx context.Context, requests []JobRequest, skipMissing bool, indexed map[string]jobs.IndexedJob) ([]result.JobStatus, error) {
	records := make([]result.JobStatus, 0, len(requests))
	heads := map[string]string{}
	for _, raw := range requests {
		req, err := s.normalizeJobRequest(ctx, raw)
		if err != nil {
			return nil, err
		}
		job, err := loadJobRequest(&req)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				entry, found := indexed[req.JobID]
				if indexed == nil {
					var indexErr error
					entry, found, indexErr = jobs.ReadIndexedJob(req.JobID)
					if indexErr != nil {
						return nil, indexErr
					}
				}
				if found && sameJobDirectory(entry.CWD, req.CWD) {
					record := indexedJobStatus(reconcileIndexedWorker(entry))
					record.LookupWarning = req.LookupWarning
					records = append(records, record)
					continue
				}
				if skipMissing {
					continue
				}
			}
			return nil, fmt.Errorf("load async job %q: %w", req.JobID, err)
		}
		job, err = reconcileWorker(jobs.NewStore(req.CWD), job)
		if err != nil {
			return nil, err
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
			return nil, fmt.Errorf("read job %s progress: %w", job.ID, err)
		}
		summary, failure, failureReason := "", "", ""
		poolStop := false
		var finishedAt *time.Time
		if jobs.IsTerminalStatus(job.Status) {
			finishedAt = &job.UpdatedAt
			stored, exists, err := readStoredResult(job.ResultPath)
			if err != nil {
				return nil, err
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
		mailbox, err := jobs.MailboxSnapshot(ctx, jobs.NewStore(req.CWD), job.ID)
		if err != nil {
			return nil, fmt.Errorf("read job %s mailbox: %w", job.ID, err)
		}
		support, err := jobs.NewStore(req.CWD).MessagingSupport(job, mailbox)
		if err != nil {
			return nil, err
		}
		records = append(records, result.JobStatus{
			LookupWarning: req.LookupWarning,
			FinishedAt:    finishedAt,
			IndexWarning:  job.IndexWarning,
			MessageStats:  mailbox.Stats(),
			Failure:       failure,
			FailureReason: failureReason,
			Version:       version.Version, Agent: job.Spec.Agent, MessagingEnabled: support.Enabled, MessagingSource: support.Source, MessagingWarning: support.Warning,
			KeepTerminalEnv: job.Spec.KeepTerminalEnv,
			LastEventAt:     progress.At, LastMessage: progress.LastMessage, Summary: summary,
			JobID: job.ID, CWD: req.CWD, Status: ResultStatusFromJob(string(job.Status)),
			Model: job.Spec.Model, Effort: job.Spec.Effort, AgentSession: job.Session(),
			StartedAt: job.CreatedAt, CapacityBackoff: !jobs.IsTerminalStatus(job.Status) && job.CapacityBackoffUntil != nil && time.Now().Before(*job.CapacityBackoffUntil),
			HeadCommit: head, FinalReceived: job.FinalReceived && !jobs.IsTerminalStatus(job.Status),
		})
	}
	return records, nil
}
