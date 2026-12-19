package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"time"

	"github.com/nklisch/peeragent/internal/jobs"
	"github.com/nklisch/peeragent/internal/result"
)

// SettleAbandonedStart seals a running job no worker ever registered for,
// after an operator's inspection: no worker identity, no pid file, no
// result, and a starter that is unrecorded (an older start) or gone. The
// same writer and terminal lock as any settlement; a late child is refused.
func SettleAbandonedStart(id, cwd string) (string, error) {
	return SettleAbandonedStartIn(jobs.NewStore(cwd), id)
}

// SettleAbandonedStartIn is SettleAbandonedStart in a given store.
func SettleAbandonedStartIn(store jobs.Store, id string) (string, error) {
	if _, err := store.Load(id); err != nil {
		return "", err
	}
	settled := false
	err := store.WithTerminalLock(id, false, func() error {
		current, err := store.Load(id)
		if err != nil {
			return err
		}
		if current.Status != jobs.StatusRunning {
			return nil
		}
		state := store.StartOf(current)
		if state != jobs.StartLegacy && state != jobs.StartAbandoned {
			return fmt.Errorf("job %s's start is %s: not abandoned", id, state)
		}
		if _, exists, err := readStoredResult(current.ResultPath); err != nil || exists {
			if err == nil {
				err = fmt.Errorf("job %s has a result: settle it with peeragent catalog repair", id)
			}
			return err
		}
		res := jobStatusResult(JobRequest{CWD: current.CWD, JobID: current.ID}, current)
		res.Status = result.StatusInterrupted
		res.Summary = "ended: its launcher exited before a worker registered"
		res.Metadata.ExitCode = 1
		res.Metadata.StopReason = "launch_abandoned"
		res.Metadata.StopMessage = "its launcher exited before a worker registered"
		res.FinalMessage = nil
		if err := WriteJobResult(current.ResultPath, res); err != nil {
			return err
		}
		current.Status = jobs.StatusInterrupted
		current.UpdatedAt = time.Now().UTC()
		if err := store.Save(current); err != nil {
			return err
		}
		settled = true
		return nil
	})
	if err != nil {
		return "", err
	}
	if !settled {
		return fmt.Sprintf("job %s was already settled", id), nil
	}
	return fmt.Sprintf("settled %s as an abandoned start", id), nil
}

// RepairJob is `peeragent catalog repair ID`: under the job's writer lock it
// reloads the record, settles a provably lost worker, and republishes the
// job's index entry. Taking the lock removes an owner file a dead process
// left. A job whose folder is gone republishes from its archived result.
func RepairJob(id, cwd string) (string, error) {
	if cwd == "" {
		found, err := jobs.LookupJob(id)
		if err != nil {
			return "", err
		}
		cwd = found
	}
	if cwd == "" {
		return "", fmt.Errorf("job %s is not indexed; pass --cwd DIR", id)
	}
	store := jobs.NewStore(cwd)
	job, err := store.Load(id)
	if errors.Is(err, fs.ErrNotExist) {
		data, err := jobs.ReadArchivedResult(id)
		if err != nil {
			return "", err
		}
		if data == nil {
			return "no record folder and no archived result: nothing to repair", nil
		}
		var res result.Result
		if err := json.Unmarshal(data, &res); err != nil || res.Metadata.JobID != id {
			return "", fmt.Errorf("archived result of %s is unreadable", id)
		}
		_, err = jobs.WriteIndexedJob(indexedEntryFromResult(res))
		return "republished from the archived result", err
	}
	if err != nil {
		return "", err
	}
	err = store.WithJobLock(id, func() error {
		job, err = store.Load(id)
		return err
	})
	if err != nil {
		return "", err
	}
	settled, err := reconcileWorker(store, job)
	if err != nil {
		return "", err
	}
	if _, err := jobs.WriteIndexedJob(jobs.JobIndexEntry(settled)); err != nil {
		return "", err
	}
	return fmt.Sprintf("republished %s (%s)", id, settled.Status), nil
}
