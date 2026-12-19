package app

import (
	"fmt"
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
	gone, err := store.WorkerGone(job)
	if err != nil {
		return job, fmt.Errorf("check job %s worker: %w", job.ID, err)
	}
	if !gone {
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
		gone, err := store.WorkerGone(current)
		if err != nil || !gone {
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
			current.Status = jobs.StatusInterrupted
			current.UpdatedAt = time.Now().UTC()
			current.CapacityBackoffUntil = nil
			current.FinalReceived = false
			res := jobStatusResult(JobRequest{CWD: current.CWD, JobID: current.ID}, current)
			res.Metadata.ExitCode = 1
			res.Metadata.StopReason = "worker_interrupted"
			res.Metadata.StopMessage = "recorded worker exited or belongs to an earlier boot or process"
			if current.Worker == nil {
				// The launcher died before any worker registered; a late
				// child of this attempt is refused (the job is terminal).
				res.Metadata.StopReason = "launch_abandoned"
				res.Metadata.StopMessage = "its launcher exited before a worker registered"
			}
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

// publishSettled updates the job index and removes the running marker on every
// protocol once a job settles, so settled jobs leave index/running and stop
// appearing as running in index/jobs.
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
