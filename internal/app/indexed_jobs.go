package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"time"

	"github.com/nklisch/peeragent/internal/jobs"
	"github.com/nklisch/peeragent/internal/result"
	"github.com/nklisch/peeragent/internal/version"
)

func setResultJobMetadata(res *result.Result, job jobs.Job) {
	res.Metadata.StartedAt = &job.CreatedAt
	if res.Metadata.Agent == "" {
		res.Metadata.Agent = job.Spec.Agent
	}
	if res.Metadata.Model == "" {
		res.Metadata.Model = job.Spec.Model
	}
	if res.Metadata.Effort == "" {
		res.Metadata.Effort = job.Spec.Effort
	}
	if res.Metadata.AgentSession == "" {
		res.Metadata.AgentSession = job.Session()
	}
	if res.Metadata.SessionAccount == "" && res.Metadata.AgentSession == job.Session() {
		res.Metadata.SessionAccount = job.SessionAccount
	}
	if res.Metadata.Account == "" {
		res.Metadata.Account = job.Account
	}
	if res.Metadata.IndexWarning == "" {
		res.Metadata.IndexWarning = job.IndexWarning
	}
	if res.Metadata.MemoryGuard == "" {
		res.Metadata.MemoryGuard = job.MemoryGuard
	}
	if res.Metadata.FollowerUnit == "" {
		res.Metadata.FollowerUnit = job.FollowerUnit
	}
	if isTerminalResultStatus(res.Status) && res.Metadata.FinishedAt == nil {
		finished := job.UpdatedAt
		if !jobs.IsTerminalStatus(job.Status) {
			finished = time.Now().UTC()
		}
		res.Metadata.FinishedAt = &finished
	}
}

func importArchivedJobMetadata(known []jobs.IndexedJob) ([]jobs.IndexedJob, error) {
	var imported []jobs.IndexedJob
	byID := map[string]int{}
	for i, entry := range known {
		if entry.ID != "" {
			byID[entry.ID] = i
		}
	}
	wrote := false
	err := jobs.VisitUnindexedArchives(known, func(data []byte, modified time.Time) error {
		var res result.Result
		if err := json.Unmarshal(data, &res); err != nil {
			return fmt.Errorf("decode archived job metadata: %w", err)
		}
		if !isTerminalResultStatus(res.Status) || res.Metadata.JobID == "" {
			return nil
		}
		if res.Metadata.FinishedAt == nil {
			res.Metadata.FinishedAt = &modified
		}
		entry := indexedEntryFromResult(res)
		prior, exists := byID[entry.ID]
		if exists && res.Metadata.StartedAt == nil {
			entry.StartedAt = known[prior].StartedAt
		}
		saved, err := jobs.WriteIndexedJob(entry)
		if err != nil {
			return fmt.Errorf("index archived job metadata: %w", err)
		}
		if exists {
			known[prior] = saved
		} else {
			imported = append(imported, saved)
		}
		wrote = true
		return nil
	})
	if err != nil {
		return nil, err
	}
	if wrote {
		if err := jobs.PruneJobIndex(); err != nil {
			return nil, err
		}
	}
	return imported, nil
}

func indexedEntryFromResult(res result.Result) jobs.IndexedJob {
	entry := jobs.IndexedJob{ID: res.Metadata.JobID, Agent: res.Metadata.Agent,
		Model: res.Metadata.Model, Effort: res.Metadata.Effort, Access: res.Metadata.Access, CWD: res.Metadata.CWD,
		AgentSession: res.Metadata.AgentSession, Account: res.Metadata.Account, SessionAccount: res.Metadata.SessionAccount, Status: JobStatusFromResult(res.Status),
		Summary: res.Summary, Failure: res.Failure, FailureReason: res.FailureReason, FinishedAt: res.Metadata.FinishedAt,
		ExitCode: res.Metadata.ExitCode, StopReason: res.Metadata.StopReason, StopMessage: res.Metadata.StopMessage}
	if res.Metadata.StartedAt != nil {
		entry.StartedAt = *res.Metadata.StartedAt
	} else {
		entry.StartedAt, _ = time.Parse("20060102T150405Z", strings.SplitN(entry.ID, "-", 2)[0])
	}
	if entry.FinishedAt == nil && isTerminalResultStatus(res.Status) {
		finished := time.Now().UTC()
		entry.FinishedAt = &finished
	}
	return entry
}

// previousSessionJobs reads the session's own jobs through the session index,
// so a resume's guard, option inheritance and inbox carryover read a handful
// of records instead of every folder the user ever ran a job in.
func previousSessionJobs(agent, session, cwd string) ([]jobs.Job, error) {
	refs, err := sessionRefs(session)
	if err != nil {
		return nil, err
	}
	// The resumed folder's own jobs are read too: a job made there without
	// the index (an older launch) still guards the session.
	entries := make([]jobs.IndexedJob, 0, len(refs))
	for _, ref := range refs {
		entry, found, err := jobs.ReadIndexedJob(ref.ID)
		if err != nil {
			return nil, err
		}
		if !found {
			entry = jobs.IndexedJob{ID: ref.ID, CWD: ref.CWD, AgentSession: session}
		}
		entries = append(entries, entry)
	}
	matches, err := jobs.SessionJobsFromIndex(agent, session, cwd, entries)
	if err != nil {
		return nil, err
	}
	for i, job := range matches {
		if job.IndexedOnly {
			continue
		}
		matches[i], err = reconcileWorker(jobs.NewStore(job.CWD), job)
		if err != nil {
			return nil, err
		}
	}
	return matches, nil
}

func readIndexedJobResult(req JobRequest) (result.Result, bool, error) {
	entry, found, err := jobs.ReadIndexedJob(req.JobID)
	if err != nil {
		return result.Result{}, false, fmt.Errorf("read indexed job %q: %w", req.JobID, err)
	}
	if !found || !sameJobDirectory(entry.CWD, req.CWD) {
		return result.Result{}, false, nil
	}
	// The job's record is absent here: it was neither loadable nor archived.
	entry = reconcileIndexedWorker(entry, true)
	summary := entry.Summary
	if summary == "" {
		summary = fmt.Sprintf("Last indexed state for job %s: %s", entry.ID, entry.Status)
	}
	return result.Result{Status: ResultStatusFromJob(string(entry.Status)), Failure: entry.Failure, FailureReason: entry.FailureReason,
		Summary: summary, ChangedFiles: []string{}, Verification: []result.Verification{},
		Metadata: result.Metadata{Version: version.Version, JobID: entry.ID, Agent: entry.Agent,
			CWD: entry.CWD, Model: entry.Model, Effort: entry.Effort, AgentSession: entry.AgentSession, Account: entry.Account, SessionAccount: entry.SessionAccount,
			ExitCode: entry.ExitCode, StopReason: entry.StopReason, StopMessage: entry.StopMessage,
			StartedAt: &entry.StartedAt, FinishedAt: entry.FinishedAt,
			IndexedOnly: true, IndexWarning: jobs.IndexedOnlyWarning}}, true, nil
}

func indexedJobStatus(entry jobs.IndexedJob) result.JobStatus {
	return result.JobStatus{Version: version.Version, JobID: entry.ID, Agent: entry.Agent,
		Model: entry.Model, Effort: entry.Effort, CWD: entry.CWD,
		Status: ResultStatusFromJob(string(entry.Status)), AgentSession: entry.AgentSession,
		StartedAt: entry.StartedAt, FinishedAt: entry.FinishedAt, Summary: entry.Summary,
		Failure: entry.Failure, FailureReason: entry.FailureReason, IndexedOnly: true, IndexWarning: jobs.IndexedOnlyWarning}
}

// Missing worktrees have no local terminal writer. Retained worker identity can
// still distinguish a live job from a process lost since the last snapshot. A
// running job whose record folder is gone (recordGone, or its whole worktree)
// and whose worker no record proves alive has ended with that folder: a worker
// that finishes after the removal keeps its result in the index and archive,
// so reaching here means no result was kept. A worker still alive keeps the
// job running.
func reconcileIndexedWorker(entry jobs.IndexedJob, recordGone bool) jobs.IndexedJob {
	if entry.Status != jobs.StatusRunning {
		return entry
	}
	workerGone := entry.Worker != nil && entry.Worker.Gone()
	worktreeGone := worktreeRemoved(entry.CWD)
	recordGone = recordGone || worktreeGone
	if !workerGone && !(recordGone && entry.Worker == nil) {
		return entry
	}
	entry.Status = jobs.StatusInterrupted
	entry.ExitCode = 1
	if recordGone {
		entry.StopReason = result.StopRecordRemoved
		entry.StopMessage = "its job record was removed; its result was not kept"
		if worktreeGone {
			entry.StopReason = result.StopWorktreeRemoved
			entry.StopMessage = "its worktree was removed; its result was not kept"
		}
		entry.Summary = "ended: " + entry.StopMessage
		if entry.AgentSession != "" {
			entry.Summary += "; resumable with --resume " + entry.AgentSession + " --cwd DIR"
		}
		return entry
	}
	entry.Summary = result.RecoverySummary(entry.Agent, result.StatusInterrupted, entry.AgentSession)
	entry.StopReason = "worker_interrupted"
	return entry
}

// worktreeRemoved says a job's folder no longer exists. Any other answer,
// including one that cannot be read, leaves the job as its index says.
func worktreeRemoved(cwd string) bool {
	if cwd == "" {
		return false
	}
	_, err := os.Stat(cwd)
	return errors.Is(err, fs.ErrNotExist)
}
