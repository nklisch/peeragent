package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"

	"github.com/nklisch/peeragent/internal/jobs"
	"github.com/nklisch/peeragent/internal/result"
)

func init() { jobs.CandidateReconciler = reconcileCandidate }

// admitLaunch refuses a new start before its reservation while catalog
// maintenance holds the store or the catalog root has a protocol conflict.
func admitLaunch() error {
	return jobs.WithMode(func(sel jobs.Selection) error { return jobs.AdmitLaunch(sel) })
}

// commandMaintenance is the bounded pass a launch (with one running
// candidate's check) and a finish run after releasing their locks. A file
// protocol root does nothing here: it keeps its legacy walks.
func commandMaintenance(checkCandidate bool) {
	sel, err := jobs.CurrentSelection()
	if err != nil || !sel.Catalogued() {
		return
	}
	_, _ = jobs.MaintainCatalog(sel, jobs.LaunchMaintenanceBudget, checkCandidate)
}

// reconcileCandidate settles a running candidate whose recorded worker is
// positively gone, through the same writer a wait or status uses. A folder
// that vanished defers to its archived result; without one the loss is
// published as the listing reports it.
func reconcileCandidate(row jobs.CatalogRow) (bool, error) {
	store := jobs.NewStore(row.CWD)
	job, err := store.Load(row.ID)
	if err == nil {
		settled, err := reconcileWorker(store, job)
		return err == nil && settled.Status != jobs.StatusRunning, err
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	if data, err := jobs.ReadArchivedResult(row.ID); err != nil {
		return false, err
	} else if data != nil {
		var res result.Result
		if json.Unmarshal(data, &res) == nil && res.Metadata.JobID == row.ID && sameJobDirectory(res.Metadata.CWD, row.CWD) && isTerminalResultStatus(res.Status) {
			_, err := jobs.WriteIndexedJob(indexedEntryFromResult(res))
			return err == nil, err
		}
	}
	if _, statErr := os.Stat(row.CWD); statErr != nil && !errors.Is(statErr, fs.ErrNotExist) {
		return false, nil
	}
	entry := reconcileIndexedWorker(row.IndexedJob(), true)
	if entry.Status == jobs.StatusRunning {
		return false, nil
	}
	_, err = jobs.WriteIndexedJob(entry)
	return err == nil, err
}

// RepairJob is `peeragent catalog repair ID`: under the job's writer lock it
// reloads the record, settles a provably lost worker, and republishes the
// row. Taking the lock removes an owner file a dead process left. A job
// whose folder is gone republishes from its archived result.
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
