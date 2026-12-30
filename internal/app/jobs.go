package app

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/nklisch/peeragent/internal/heavy"
	"github.com/nklisch/peeragent/internal/jobs"
	"github.com/nklisch/peeragent/internal/result"
	"github.com/nklisch/peeragent/internal/version"
)

// JobRequest identifies a repository-local asynchronous job. CWD is optional
// at the application boundary; an empty value uses the per-user job index,
// then falls back to the service's working-directory port for unindexed jobs.
type JobRequest struct {
	LookupWarning string
	CWD           string
	JobID         string
	// Reason is why a cancel ends a parked turn.
	Reason string
}

// JobStatus returns the compact lifecycle state for one repository-local job.
// Missing job state is a structured exit-code-4 result for CLI compatibility;
// malformed persisted state is returned as an infrastructure error.
func (s *Service) JobStatus(ctx context.Context, raw JobRequest) (res result.Result, err error) {
	req, err := s.normalizeJobRequest(ctx, raw)
	if err != nil {
		return result.Result{}, err
	}

	defer func() { res.Metadata.LookupWarning = req.LookupWarning }()
	job, store, jobDir, err := loadJobRequestWithResolver(&req, nil, nil)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			res, found, archiveErr := readArchivedJobResult(req)
			if archiveErr != nil {
				return result.Result{}, archiveErr
			}
			if !found {
				return JobLookupFailureResult(req, err), nil
			}
			res.Details, res.FinalMessage, res.Conversation = "", nil, nil
			// Status reports whether lookup succeeded, not the target's exit code.
			res.Metadata.ExitCode = 0
			return res, nil
		}
		return result.Result{}, fmt.Errorf("load async job %q: %w", req.JobID, err)
	}

	jobStore := store.Pinned(jobDir)
	job, err = reconcileWorker(jobStore, job)
	if err != nil {
		return result.Result{}, err
	}
	res = jobStatusResult(req, job)
	if jobs.IsTerminalStatus(job.Status) {
		stored, exists, err := readStoredResult(job.ResultPath)
		if err != nil {
			return result.Result{}, err
		}
		if exists {
			res.Metadata.Version = cmp.Or(stored.Metadata.Version, res.Metadata.Version)
			res.Failure = stored.Failure
			// An account pool's stop keeps its own words: the accounts and
			// what to run.
			if job.Status == jobs.StatusFailed || job.Status == jobs.StatusUsageLimited || stored.Metadata.UsageScope != "" {
				res.Summary = stored.Summary
			}
			res.FailureReason = stored.FailureReason
			res.Metadata.StopReason = stored.Metadata.StopReason
			res.Metadata.StopMessage = stored.Metadata.StopMessage
			res.Metadata.Seal = stored.Metadata.Seal
			if res.Metadata.Seal == nil {
				res.Metadata.Seal = job.Seal
			}
		}
	}
	if err := addMessagingWithStore(ctx, &res, jobStore, job, false); err != nil {
		return result.Result{}, err
	}
	if err := addProgress(&res, job); err != nil {
		return result.Result{}, err
	}
	return res, nil
}

// JobResult returns the persisted terminal result, or running while the child
// has not produced result.json yet. Result JSON is decoded here so job-state
// interpretation remains centralized and corrupt storage stays distinguishable
// from an ordinary in-flight job.
func (s *Service) JobResult(ctx context.Context, raw JobRequest) (result.Result, error) {
	return s.jobResult(ctx, raw, true, true)
}

// PollJobResult is the waiter's result read. In-flight messages can be large;
// waiters need only lifecycle metadata until a terminal result is available.
func (s *Service) PollJobResult(ctx context.Context, raw JobRequest) (result.Result, error) {
	return s.jobResult(ctx, raw, false, true)
}

// PollOwnedJobResult reads completion for a caller holding the worker handle.
// Only that handle's exit handler decides worker loss; an observer must not
// publish interruption before the owner can preserve the exit code and logs.
func (s *Service) PollOwnedJobResult(ctx context.Context, raw JobRequest) (result.Result, error) {
	return s.jobResult(ctx, raw, false, false)
}

func (s *Service) jobResult(ctx context.Context, raw JobRequest, includeRunningMessage, reconcile bool) (result.Result, error) {
	res, _, _, _, err := s.jobResultWithJob(ctx, raw, includeRunningMessage, reconcile, nil)
	return res, err
}

func (s *Service) jobResultWithJob(ctx context.Context, raw JobRequest, includeRunningMessage, reconcile bool, resolver *jobs.StoreResolver) (res result.Result, loadedJob jobs.Job, loadedStore jobs.Store, hasJob bool, err error) {
	req, err := s.normalizeJobRequest(ctx, raw)
	if err != nil {
		return result.Result{}, jobs.Job{}, jobs.Store{}, false, err
	}

	defer func() { res.Metadata.LookupWarning = req.LookupWarning }()
	job, store, jobDir, err := loadJobRequestWithResolver(&req, resolver, nil)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			res, err = archivedJobResult(req, err)
			return res, jobs.Job{}, jobs.Store{}, false, err
		}
		return result.Result{}, jobs.Job{}, jobs.Store{}, false, fmt.Errorf("load async job %q: %w", req.JobID, err)
	}

	jobStore := store.Pinned(jobDir)
	if reconcile {
		job, err = reconcileWorker(jobStore, job)
		if err != nil {
			return result.Result{}, jobs.Job{}, jobs.Store{}, false, err
		}
	}
	content, err := jobs.ReadFile(job.ResultPath)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			res := runningJobResultForRequest(req, job)
			res.Metadata.MessagePath = job.MessagePath
			res.Metadata.FinalReceived = job.FinalReceived
			if !includeRunningMessage {
				return res, job, jobStore, true, nil
			}
			if err := enrichJobResult(&res, job); err != nil {
				return result.Result{}, jobs.Job{}, jobs.Store{}, false, err
			}
			err := addMessagingWithStore(ctx, &res, jobStore, job, true)
			return res, job, jobStore, true, err
		}
		return result.Result{}, jobs.Job{}, jobs.Store{}, false, fmt.Errorf("read async job %q result: %w", req.JobID, err)
	}

	var stored result.Result
	if err := json.Unmarshal(content, &stored); err != nil {
		return result.Result{}, jobs.Job{}, jobs.Store{}, false, fmt.Errorf("decode async job %q result: %w", req.JobID, err)
	}
	if err := enrichJobResult(&stored, job); err != nil {
		return result.Result{}, jobs.Job{}, jobs.Store{}, false, err
	}
	if err := addMessagingWithStore(ctx, &stored, jobStore, job, true); err != nil {
		return result.Result{}, jobs.Job{}, jobs.Store{}, false, err
	}
	return stored, job, jobStore, true, nil
}

func (s *Service) normalizeJobRequest(ctx context.Context, raw JobRequest) (JobRequest, error) {
	if s == nil {
		return JobRequest{}, errors.New("job service is unavailable")
	}
	if ctx == nil {
		return JobRequest{}, errors.New("job context is nil")
	}
	if err := ctx.Err(); err != nil {
		return JobRequest{}, err
	}

	raw.JobID = strings.TrimSpace(raw.JobID)
	if raw.JobID == "" {
		return JobRequest{}, errors.New("job id is required")
	}
	if err := jobs.ValidateID(raw.JobID); err != nil {
		return JobRequest{}, err
	}
	raw.CWD = strings.TrimSpace(raw.CWD)
	if raw.CWD == "" {
		if s.workingDirectory == nil {
			return JobRequest{}, errors.New("resolve cwd: working-directory resolver is nil")
		}
		indexed, err := jobs.LookupJob(raw.JobID)
		if err != nil {
			return JobRequest{}, err
		}
		if indexed != "" {
			raw.CWD = indexed
			return raw, nil
		}
		cwd, err := s.workingDirectory()
		if err != nil {
			return JobRequest{}, fmt.Errorf("resolve cwd: %w", err)
		}
		raw.CWD = strings.TrimSpace(cwd)
		if raw.CWD == "" {
			return JobRequest{}, errors.New("resolve cwd: working directory is empty")
		}
	}

	return raw, nil
}

// Try the requested folder once before consulting the locator on a lookup miss.
// Corrupt and unreadable local state keep their error instead of falling back.
func loadJobRequest(req *JobRequest) (jobs.Job, error) {
	job, _, _, err := loadJobRequestWithResolver(req, nil, nil)
	return job, err
}

func loadJobRequestWithResolver(req *JobRequest, resolver *jobs.StoreResolver, indexed map[string]jobs.IndexedJob) (jobs.Job, jobs.Store, string, error) {
	store := resolver.Store(req.CWD)
	job, jobDir, err := store.LoadWithDir(req.JobID)
	if err == nil {
		req.CWD = job.CWD
		return job, store, jobDir, nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return job, store, jobDir, err
	}
	var indexedCWD string
	if entry, ok := indexed[req.JobID]; ok {
		indexedCWD = entry.CWD
	} else {
		var lookupErr error
		indexedCWD, lookupErr = jobs.LookupJob(req.JobID)
		if lookupErr != nil {
			return job, store, jobDir, lookupErr
		}
	}
	if indexedCWD == "" || sameJobDirectory(indexedCWD, req.CWD) {
		return job, store, jobDir, err
	}
	req.LookupWarning = fmt.Sprintf("no job %s under %s; using indexed folder %s", req.JobID, req.CWD, indexedCWD)
	req.CWD = indexedCWD
	store = resolver.Store(req.CWD)
	job, jobDir, err = store.LoadWithDir(req.JobID)
	return job, store, jobDir, err
}

func jobStatusResult(req JobRequest, job jobs.Job) result.Result {
	res := result.Result{
		Status:       ResultStatusFromJob(string(job.Status)),
		Summary:      fmt.Sprintf("Async job %s is %s", job.ID, job.Status),
		ChangedFiles: []string{},
		Verification: []result.Verification{},
		Metadata: result.Metadata{
			Version:          cmp.Or(job.Version, version.Version),
			MemoryGuard:      job.MemoryGuard,
			Model:            job.Spec.Model,
			Effort:           job.Spec.Effort,
			ResumeWarning:    job.ResumeWarning,
			MessagingEnabled: job.MessagingEnabled,
			KeepTerminalEnv:  job.Spec.KeepTerminalEnv,
			AgentSession:     job.Session(),
			CWD:              req.CWD,
			ExitCode:         0,
			JobID:            job.ID,
		},
	}
	if job.FinalReceived && !jobs.IsTerminalStatus(job.Status) {
		res.Summary = "final message received, process still alive"
	}
	res.Metadata.FinalReceived = job.FinalReceived
	if job.Status == jobs.StatusCapacity {
		res.Summary = result.CapacitySummary(job.Spec.Agent, job.Session())
	}
	if job.Status == jobs.StatusOutputLimit {
		res.Summary = result.OutputLimitSummary(job.Spec.Agent, job.Session())
	}
	if job.Status == jobs.StatusAuthRequired || job.Status == jobs.StatusInterrupted {
		res.Summary = result.RecoverySummary(job.Spec.Agent, res.Status, job.Session())
	}
	setResultJobMetadata(&res, job)
	return res
}

func runningJobResultForRequest(req JobRequest, job jobs.Job) result.Result {
	return result.Result{
		Status:       result.StatusRunning,
		Summary:      fmt.Sprintf("Async job %s is still running", job.ID),
		ChangedFiles: []string{},
		Verification: []result.Verification{},
		Metadata: result.Metadata{
			Version:          cmp.Or(job.Version, version.Version),
			MemoryGuard:      job.MemoryGuard,
			Agent:            job.Spec.Agent,
			IndexWarning:     job.IndexWarning,
			StartedAt:        &job.CreatedAt,
			Model:            job.Spec.Model,
			Effort:           job.Spec.Effort,
			ResumeWarning:    job.ResumeWarning,
			MessagingEnabled: job.MessagingEnabled,
			KeepTerminalEnv:  job.Spec.KeepTerminalEnv,
			AgentSession:     job.Session(),
			CWD:              req.CWD,
			ExitCode:         0,
			JobID:            job.ID,
		},
	}
}

// JobLookupFailureResult preserves the CLI's established missing-job contract
// for all inbound adapters without terminating the current process.
func JobLookupFailureResult(req JobRequest, err error) result.Result {
	return result.Result{
		Status:       result.StatusNotFound,
		Summary:      fmt.Sprintf("no job %s under %s", req.JobID, req.CWD),
		ChangedFiles: []string{},
		Verification: []result.Verification{},
		Metadata: result.Metadata{
			CWD:      req.CWD,
			ExitCode: 4,
			JobID:    req.JobID,
		},
	}
}

// ResultStatusFromJob is the one mapping from persisted lifecycle values to
// the public result contract. Unknown values stay conservatively running.
func ResultStatusFromJob(status string) result.Status {
	switch jobs.Status(status) {
	case jobs.StatusComplete:
		return result.StatusSuccess
	case jobs.StatusAuthRequired:
		return result.StatusAuthRequired
	case jobs.StatusInterrupted:
		return result.StatusInterrupted
	case jobs.StatusOutputLimit:
		return result.StatusOutputLimit
	case jobs.StatusUsageLimited:
		return result.StatusUsageLimited
	case jobs.StatusCapacity:
		return result.StatusCapacity
	case jobs.StatusFailed:
		return result.StatusFailed
	case jobs.StatusCancelled:
		return result.StatusCancelled
	default:
		return result.StatusRunning
	}
}

// IsTerminalJobStatus keeps the application-facing helper compatible with its
// string boundary while delegating terminal membership to the jobs package.
func IsTerminalJobStatus(status string) bool {
	return jobs.IsTerminalStatus(jobs.Status(status))
}

// JobStatusFromResult maps an application result back to the typed persisted
// job lifecycle value used by job.json.
func JobStatusFromResult(status result.Status) jobs.Status {
	switch status {
	case result.StatusAuthRequired:
		return jobs.StatusAuthRequired
	case result.StatusInterrupted:
		return jobs.StatusInterrupted
	case result.StatusOutputLimit:
		return jobs.StatusOutputLimit
	case result.StatusUsageLimited:
		return jobs.StatusUsageLimited
	case result.StatusCapacity:
		return jobs.StatusCapacity
	case result.StatusSuccess:
		return jobs.StatusComplete
	case result.StatusCancelled:
		return jobs.StatusCancelled
	default:
		return jobs.StatusFailed
	}
}

// liveJobsLimit is how long a turn's end waits for heavy's list of live jobs;
// a cancellation, which someone waits on, gives it less.
const (
	liveJobsLimit       = 10 * time.Second
	cancelLiveJobsLimit = 2 * time.Second
)

// FinishJob commits a natural child result using the same lock and terminal
// conflict rules as cancellation. It remains an application operation even
// though the child-run CLI is the adapter that invokes it.
func FinishJob(store jobs.Store, job jobs.Job, res result.Result) error {
	if res.Status == result.StatusFailed && res.FailureReason == "" {
		res.FailureReason = res.Summary
	}
	res.Metadata.JobID = job.ID
	if res.Metadata.CWD == "" {
		res.Metadata.CWD = job.CWD
	}

	pid, _ := store.ReadPID(job.ID)
	session := res.Metadata.AgentSession
	if session == "" {
		session = job.Session()
	}
	liveKnown := true
	res.PendingHeavySteps, liveKnown = heavy.Pending(pid, session, liveJobsLimit)
	targetStatus := JobStatusFromResult(res.Status)
	recordMissing := false
	var sealed *jobs.TurnEnd
	// The result waits for the lock as long as another process holds it: a
	// holder slow to let go never turns a finished job into a failed one.
	err := store.WithTerminalLock(job.ID, true, func() error {
		current, err := store.Load(job.ID)
		if errors.Is(err, fs.ErrNotExist) {
			// Something remade the removed folder, a lock among them: the
			// record itself is still gone.
			recordMissing = true
		}
		if err != nil {
			return err
		}
		prior, exists, err := readStoredResult(current.ResultPath)
		if err != nil {
			return err
		}
		// A worker that actually finishes disproves an earlier worker_interrupted
		// seal; never discard its real result. Explicit cancellations and other
		// terminal winners keep their precedence.
		wrongSeal := current.Status == jobs.StatusInterrupted &&
			((exists && prior.Metadata.StopReason == "worker_interrupted") ||
				(current.Seal != nil && current.Seal.Reason == "worker_interrupted"))
		if !wrongSeal {
			if jobs.IsTerminalStatus(current.Status) && current.Status != targetStatus {
				return nil
			}
			if exists && isTerminalResultStatus(prior.Status) && prior.Status != res.Status {
				current.Status = JobStatusFromResult(prior.Status)
				_, err := store.SaveGuarded(current)
				return err
			}
		} else {
			if res.Metadata.Seal == nil {
				if exists && prior.Metadata.Seal != nil {
					res.Metadata.Seal = prior.Metadata.Seal
				} else {
					res.Metadata.Seal = current.Seal
				}
			}
			note := "worker finished after an earlier worker_interrupted seal; real result kept"
			if res.Metadata.RecordWarning != "" {
				res.Metadata.RecordWarning += "; " + note
			} else {
				res.Metadata.RecordWarning = note
			}
		}
		res.Metadata.ResumeWarning = current.ResumeWarning
		setResultJobMetadata(&res, current)
		// Seal the turn with its result: what it parked on or finished with,
		// and the live jobs it submitted outside its wait set.
		// A side record that cannot be read never costs the turn its result.
		set, setErr := store.ReadWaitSet(job.ID)
		report, reportErr := store.ReadReport(job.ID)
		sealed = jobs.EndOfTurn(targetStatus, current.Spec.Returns, set, report, time.Now())
		if err := errors.Join(setErr, reportErr); err != nil {
			sealed.Unread(err)
		}
		var live []jobs.LiveJob
		for _, step := range res.PendingHeavySteps {
			live = append(live, jobs.LiveJob{Kind: RunnerHeavy, Job: step.Job, State: step.State, Command: step.Command})
		}
		sealed.LeaveLive(set, live, liveKnown)
		res.TurnEnd, current.TurnEnd = sealed, sealed
		if err := WriteJobResult(current.ResultPath, res); err != nil {
			return err
		}
		if res.Metadata.AgentSession != "" {
			current.Spec.Resume = res.Metadata.AgentSession
			current.AgentSession = res.Metadata.AgentSession
			current.SessionAccount = res.Metadata.SessionAccount
		}
		current.CapacityBackoffUntil = nil
		current.Status = targetStatus
		if wrongSeal {
			return store.Save(current)
		}
		_, err = store.SaveGuarded(current)
		return err
	})
	if err != nil && errors.Is(err, fs.ErrNotExist) && (recordMissing || store.RecordRemoved(job.ID)) {
		return keepRemovedJobResult(job, res)
	}
	removeErr := store.RemovePID(job.ID)
	if err != nil {
		return err
	}
	removeErr = errors.Join(removeErr, dropLauncherToken(job))
	if session != "" {
		removeErr = errors.Join(removeErr, jobs.IndexSessionJob(session, job.ID, job.CWD))
	}
	if sealed != nil && sealed.Kind == jobs.TurnSuspended {
		removeErr = errors.Join(removeErr, jobs.OpenContinuation(job.ID, job.CWD))
	}
	return removeErr
}

// keepRemovedJobResult keeps the result of a job whose record folder was
// removed while it ran, most often with its worktree, where that removal does
// not reach: the per-user index and result archive that --wait, --result and
// --status read once the folder is gone. Nothing is written under the folder.
func keepRemovedJobResult(job jobs.Job, res result.Result) error {
	// No folder to lock: the result guard serializes this with every other
	// terminal contender and with archive expiry. A terminal result already
	// archived for the job wins; nothing recreates the folder.
	return jobs.WithResultLock(job.ID, true, func() error {
		if data, err := jobs.ReadArchivedResult(job.ID); err == nil && data != nil {
			var prior result.Result
			if json.Unmarshal(data, &prior) == nil && prior.Metadata.JobID == job.ID && isTerminalResultStatus(prior.Status) {
				return nil
			}
		}
		return keepRemovedJobResultLocked(job, res)
	})
}

func keepRemovedJobResultLocked(job jobs.Job, res result.Result) error {
	res.Metadata.ResumeWarning = job.ResumeWarning
	setResultJobMetadata(&res, job)
	if res.TurnEnd == nil {
		// What the turn parked on or reported went with the folder: a report its launch asked for reads as missing.
		res.TurnEnd = jobs.EndOfTurn(JobStatusFromResult(res.Status), job.Spec.Returns, nil, nil, time.Now())
	}
	encoded, err := result.FormatJSON(res)
	if err != nil {
		return err
	}
	if warnings := keepTerminalResult(res, append(encoded, '\n')); len(warnings) > 0 {
		return fmt.Errorf("keep job %s result after its record folder was removed: %s", job.ID, strings.Join(warnings, "; "))
	}
	return nil
}

// keepTerminalResult writes a terminal result's index entry and archive copy,
// both outside the worktree, and says what it could not write.
func keepTerminalResult(res result.Result, encoded []byte) []string {
	var warnings []string
	// The terminal index entry tells waiters they can collect the report.
	if err := jobs.ArchiveResult(res.Metadata.JobID, encoded); err != nil {
		warnings = append(warnings, "archive terminal result: "+err.Error())
	}
	if _, err := jobs.WriteIndexedJob(indexedEntryFromResult(res)); err != nil {
		warnings = append(warnings, "index terminal metadata: "+err.Error())
	} else if err := jobs.PruneJobIndex(); err != nil {
		warnings = append(warnings, "prune job index: "+err.Error())
	}
	return warnings
}

// WriteJobResult is the canonical atomic result-file writer used by child
// completion and cancellation.
func WriteJobResult(path string, res result.Result) error {
	encoded, err := result.FormatJSON(res)
	if err != nil {
		return err
	}
	if err := jobs.AtomicWriteFile(path, append(encoded, '\n'), 0o644); err != nil {
		return err
	}
	if res.Metadata.JobID != "" && isTerminalResultStatus(res.Status) {
		warnings := keepTerminalResult(res, append(encoded, '\n'))
		if len(warnings) > 0 {
			// Index storage is optional: preserve completion and expose the limitation
			// in the repository result instead of turning completed work into failure.
			warning := strings.Join(warnings, "; ")
			if res.Metadata.IndexWarning != "" {
				warning = res.Metadata.IndexWarning + "; " + warning
			}
			res.Metadata.IndexWarning = warning
			encoded, err := result.FormatJSON(res)
			if err != nil {
				return err
			}
			return jobs.AtomicWriteFile(path, append(encoded, '\n'), 0o644)
		}
	}
	return nil
}

type storedResultSummary struct {
	Failure       string `json:"failure,omitempty"`
	FailureReason string `json:"failure_reason,omitempty"`
	Summary       string `json:"summary"`
	Metadata      struct {
		UsageScope string     `json:"usage_scope,omitempty"`
		FinishedAt *time.Time `json:"finished_at,omitempty"`
	} `json:"metadata"`
}

func readStoredResultSummary(path string) (storedResultSummary, bool, error) {
	content, err := jobs.ReadFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return storedResultSummary{}, false, nil
		}
		return storedResultSummary{}, false, err
	}
	var stored storedResultSummary
	if err := json.Unmarshal(content, &stored); err != nil {
		return storedResultSummary{}, true, fmt.Errorf("decode async job result: %w", err)
	}
	return stored, true, nil
}

func readStoredResult(path string) (result.Result, bool, error) {
	content, err := jobs.ReadFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return result.Result{}, false, nil
		}
		return result.Result{}, false, err
	}
	var stored result.Result
	if err := json.Unmarshal(content, &stored); err != nil {
		return result.Result{}, true, fmt.Errorf("decode async job result: %w", err)
	}
	return stored, true, nil
}

func isTerminalResultStatus(status result.Status) bool {
	for _, persisted := range []jobs.Status{
		jobs.StatusCapacity,
		jobs.StatusUsageLimited,
		jobs.StatusOutputLimit,
		jobs.StatusAuthRequired,
		jobs.StatusInterrupted,
		jobs.StatusComplete,
		jobs.StatusFailed,
		jobs.StatusCancelled,
	} {
		if ResultStatusFromJob(string(persisted)) == status && jobs.IsTerminalStatus(persisted) {
			return true
		}
	}
	return false
}

func terminalJobResult(req JobRequest, job jobs.Job) (result.Result, error) {
	stored, exists, err := readStoredResult(job.ResultPath)
	if err != nil {
		return result.Result{}, err
	}
	if exists {
		return stored, nil
	}
	return jobStatusResult(req, job), nil
}

// Fall back only for absent repository state. Corrupt or unreadable local state
// still reports its own error, and an explicit directory keeps its precedence.
func archivedJobResult(req JobRequest, missing error) (result.Result, error) {
	res, found, err := readArchivedJobResult(req)
	if err != nil {
		return result.Result{}, err
	}
	if !found {
		return JobLookupFailureResult(req, missing), nil
	}
	return res, nil
}

func readArchivedJobResult(req JobRequest) (result.Result, bool, error) {
	content, err := jobs.ReadArchivedResult(req.JobID)
	if err != nil {
		return result.Result{}, false, fmt.Errorf("read archived job %q result: %w", req.JobID, err)
	}
	if len(content) == 0 {
		indexed, found, err := readIndexedJobResult(req)
		if err != nil || !found || !isTerminalResultStatus(indexed.Status) {
			return indexed, found, err
		}
		// Completion may have landed between the archive and index reads.
		content, err = jobs.ReadArchivedResult(req.JobID)
		if err != nil {
			return result.Result{}, false, fmt.Errorf("recheck archived job %q result: %w", req.JobID, err)
		}
		if len(content) == 0 {
			return indexed, true, nil
		}
	}
	var res result.Result
	if err := json.Unmarshal(content, &res); err != nil {
		return result.Result{}, false, fmt.Errorf("decode archived job %q result: %w", req.JobID, err)
	}
	if !isTerminalResultStatus(res.Status) || res.Metadata.JobID != req.JobID || !sameJobDirectory(res.Metadata.CWD, req.CWD) {
		return result.Result{}, false, nil
	}
	if res.Status == result.StatusFailed {
		res.FinalMessage = nil
	}
	return res, true, nil
}

func sameJobDirectory(a, b string) bool {
	a, b = filepath.Clean(a), filepath.Clean(b)
	// Windows and the default macOS filesystem ignore path case. Linux keeps
	// differently cased directory names distinct.
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		return strings.EqualFold(a, b)
	}
	return a == b
}
