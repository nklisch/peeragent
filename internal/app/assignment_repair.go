package app

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/nklisch/peeragent/internal/jobs"
)

// Older workers can rewrite job.json or launch another turn with the old
// origin. Keep an audited correction beside the replacement prompt, scoped
// to both its follower and the exact assignment it replaced.
const assignmentCorrection = "replaces-assignment"

func correctedAssignment(job jobs.Job) (*jobs.JobRef, error) {
	if !isValidFollowerUnit(job.FollowerUnit) {
		return nil, nil
	}
	id := strings.TrimSuffix(strings.TrimPrefix(job.FollowerUnit, followerPrefix), ".service")
	if id == job.Origin.ID || jobs.ValidateID(id) != nil {
		return nil, nil
	}
	cwd, err := jobs.LookupJob(id)
	if err != nil {
		return nil, err
	}
	_, dir, err := jobs.NewStore(cwd).LoadWithDir(id)
	if err != nil {
		return nil, err
	}
	old, err := jobs.ReadFile(filepath.Join(dir, assignmentCorrection))
	if err != nil {
		return nil, err
	}
	if string(old) != job.Origin.ID {
		return nil, nil
	}
	return &jobs.JobRef{ID: id, CWD: cwd}, nil
}

// RepairAssignment records a confirmed replacement and updates the named
// turn for workers still using the old executable.
func RepairAssignment(source, old, id string) error {
	cwd, err := jobs.LookupJob(id)
	if err != nil {
		return err
	}
	store := jobs.NewStore(cwd)
	return store.WithJobLockBlocking(id, func() error {
		job, dir, err := store.LoadWithDir(id)
		if err != nil {
			return err
		}
		if job.FollowerUnit != FollowerUnitName(source) || job.Origin == nil || (job.Origin.ID != old && job.Origin.ID != source) {
			return fmt.Errorf("job %s does not match the confirmed assignment chain", id)
		}
		if id == source && job.Origin.ID == old {
			prompt, err := store.ReadPrompt(id)
			if err != nil {
				return err
			}
			if strings.TrimSpace(prompt) == "" {
				return fmt.Errorf("job %s has an empty assignment", id)
			}
			if err := jobs.AtomicWriteFile(filepath.Join(dir, assignmentCorrection), []byte(old), 0o600); err != nil {
				return err
			}
		}
		ref := assignmentOf(job)
		if ref.ID != source {
			return fmt.Errorf("repair the source job %s first", source)
		}
		if job.Origin.ID == source {
			return nil
		}
		job.Origin = ref
		return store.Save(job)
	})
}
