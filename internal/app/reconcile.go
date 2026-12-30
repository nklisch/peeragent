package app

import (
	"fmt"
	"os"
	"time"

	"github.com/nklisch/peeragent/internal/executil"
	"github.com/nklisch/peeragent/internal/jobs"
	"github.com/nklisch/peeragent/internal/result"
)

// Reconcile only after positive evidence of death. The second read under the
// writer lock lets a natural terminal publication win a concurrent observation.
func reconcileWorker(store jobs.Store, job jobs.Job) (jobs.Job, error) {
	if job.Status != jobs.StatusRunning {
		return job, nil
	}
	check, err := store.CheckWorker(job)
	if err != nil {
		return job, fmt.Errorf("check job %s worker: %w", job.ID, err)
	}
	if !check.Gone {
		return job, nil
	}
	var settledResult *result.Result
	sealed := false
	err = store.WithTerminalLock(job.ID, false, func() error {
		current, err := store.Load(job.ID)
		if err != nil {
			return err
		}
		job = current
		if current.Status != jobs.StatusRunning {
			return nil
		}
		check, err := store.CheckWorker(current)
		if err != nil || !check.Gone {
			return err
		}
		prior, exists, err := readStoredResult(current.ResultPath)
		if err != nil {
			return err
		}
		if exists && isTerminalResultStatus(prior.Status) {
			current.Status = JobStatusFromResult(prior.Status)
			settledResult = &prior
		} else {
			now := time.Now().UTC()
			stopReason := "worker_interrupted"
			baseMsg := "recorded worker exited or belongs to an earlier boot or process"
			if current.Worker == nil {
				// The launcher died before any worker registered; a late
				// child of this attempt is refused (the job is terminal).
				stopReason = "launch_abandoned"
				baseMsg = "its launcher exited before a worker registered"
			}
			by := jobs.SelfIdentity()
			caller := jobs.DescribeCaller(os.Args)
			seal := &jobs.SealRecord{
				At:     now,
				By:     by,
				Caller: caller,
				Reason: stopReason,
				Check:  check,
			}
			callerNote := fmt.Sprintf("pid %d", by.PID)
			if caller != "" {
				callerNote += " (" + caller + ")"
			}
			current.Status = jobs.StatusInterrupted
			current.UpdatedAt = now
			current.CapacityBackoffUntil = nil
			current.FinalReceived = false
			current.Seal = seal
			res := jobStatusResult(JobRequest{CWD: current.CWD, JobID: current.ID}, current)
			res.Metadata.ExitCode = 1
			res.Metadata.StopReason = stopReason
			res.Metadata.StopMessage = fmt.Sprintf("%s (evidence: %s; sealed by %s)", baseMsg, check.Evidence, callerNote)
			res.Metadata.Seal = seal
			if err := enrichJobResult(&res, current); err != nil {
				return err
			}
			if err := addProgress(&res, current); err != nil {
				return err
			}
			// The last message remains progress, never an invented final handback.
			res.FinalMessage = nil
			if err := WriteJobResult(current.ResultPath, res); err != nil {
				return err
			}
			settledResult = &res
		}
		if err := store.Save(current); err != nil {
			return err
		}
		job = current
		sealed = true
		return store.RemovePID(job.ID)
	})
	if err == nil && job.Status != jobs.StatusRunning {
		if sealed && job.Scope != "" {
			_ = executil.StopScope(job.Scope)
		}
		publishSettled(job, settledResult)
	}
	return job, err
}

// publishSettled updates index/jobs and removes the index/running marker once
// a job settles, so settled jobs leave index/running and stop appearing as
// running in index/jobs.
func publishSettled(job jobs.Job, res *result.Result) {
	if res == nil {
		if prior, exists, err := readStoredResult(job.ResultPath); err == nil && exists && isTerminalResultStatus(prior.Status) {
			res = &prior
		}
	}
	var entry jobs.IndexedJob
	if res != nil {
		entry = indexedEntryFromResult(*res)
		entry.Worker = job.Worker
		entry.Status = job.Status
	} else {
		entry = jobs.JobIndexEntry(job)
	}
	_, _ = jobs.WriteIndexedJob(entry)
}
