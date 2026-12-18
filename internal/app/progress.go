package app

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/nklisch/peeragent/internal/executil"
	"github.com/nklisch/peeragent/internal/jobs"
	"github.com/nklisch/peeragent/internal/result"
	"github.com/nklisch/peeragent/internal/version"
)

// ProgressRecorder records a running job's progress for its worker. An
// observation whose record finds the job's lock busy past the bounded wait
// (another live process holds it) is kept and written with the next one,
// instead of ending the run. It does not wait without bound: while it waits,
// the worker reads none of the target's output, and the holder can be the
// target's own `peeragent inbox`, whose output the target may stop reading
// while its own writes to the worker are not read. Progress is what a status
// read shows while the job runs; the terminal result is written regardless.
type ProgressRecorder struct {
	store jobs.Store
	id    string
	mu    sync.Mutex
	kept  *executil.Progress
}

func NewProgressRecorder(store jobs.Store, id string) *ProgressRecorder {
	return &ProgressRecorder{store: store, id: id}
}

// Record writes an observation, folding in any kept one.
func (r *ProgressRecorder) Record(progress executil.Progress) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.kept != nil {
		progress = foldProgress(*r.kept, progress)
	}
	err := RecordJobProgress(r.store, r.id, progress)
	if errors.Is(err, jobs.ErrLockBusy) {
		r.kept = &progress
		return nil
	}
	r.kept = nil
	return err
}

// foldProgress is the newer observation, with what it leaves unsaid taken from
// the one kept before it.
func foldProgress(kept, next executil.Progress) executil.Progress {
	if next.Event == "" {
		next.Event = kept.Event
	}
	if next.LastMessage == "" {
		next.LastMessage = kept.LastMessage
	}
	if next.Message == "" {
		next.Message = kept.Message
	}
	if next.AgentSession == "" {
		next.AgentSession, next.Account = kept.AgentSession, kept.Account
	}
	return next
}

// RecordJobProgress shares cancellation's lock, so an observation can never
// overwrite a terminal winner. Messages live separately to keep status cheap.
// A job whose record folder was removed while it ran (its worktree removed)
// has nowhere to record progress; the run goes on and keeps its result at finish.
func RecordJobProgress(store jobs.Store, id string, progress executil.Progress) error {
	err := recordJobProgress(store, id, progress)
	if errors.Is(err, fs.ErrNotExist) && store.RecordRemoved(id) {
		return nil
	}
	return err
}

func recordJobProgress(store jobs.Store, id string, progress executil.Progress) error {
	return store.WithJobLock(id, func() error {
		job, err := store.Load(id)
		if err != nil {
			return err
		}
		if jobs.IsTerminalStatus(job.Status) {
			return nil
		}
		var eventAt *time.Time
		var eventPreview string
		if progress.Event != "" || progress.Message != "" {
			preview := progress.LastMessage
			if preview == "" && progress.Message == "" && job.MessagePath != "" {
				previous, err := jobs.ReadProgress(job.LogPath)
				if err != nil {
					return fmt.Errorf("read previous job progress: %w", err)
				}
				preview = previous.LastMessage
			}
			if preview == "" && progress.Message != "" {
				preview = executil.MessagePreview(progress.Message)
			}
			now := time.Now().UTC()
			if err := jobs.AppendProgress(job.LogPath, jobs.Progress{At: &now, Event: progress.Event, LastMessage: preview}); err != nil {
				return fmt.Errorf("append job %s progress: %w", id, err)
			}
			eventAt, eventPreview = &now, preview
		}
		// A session and the account it was opened on are one pair: the
		// account changes only with a session agy opened there.
		newSession := progress.AgentSession != "" && (progress.AgentSession != job.AgentSession || progress.Account != job.SessionAccount)
		changed := newSession || progress.Message != "" || job.FinalReceived != progress.FinalReceived
		if !changed {
			return nil
		}
		// A job launched with no session began this one: the session index
		// then holds every job of the session from its first.
		beganSession := newSession && job.Spec.Resume == "" && job.AgentSession == ""
		if progress.AgentSession != "" {
			job.Spec.Resume = progress.AgentSession
			job.AgentSession = progress.AgentSession
			job.SessionAccount = progress.Account
		}
		if progress.Message != "" {
			job.MessagePath = filepath.Join(filepath.Dir(job.LogPath), "message.txt")
			if err := jobs.AtomicWriteFile(job.MessagePath, []byte(progress.Message), 0o644); err != nil {
				return err
			}
		}
		job.FinalReceived = progress.FinalReceived
		if err := store.Save(job); err != nil {
			return err
		}
		if sel, held := jobs.HeldSelection(); held && sel.Catalogued() && !newSession {
			// The catalog carries the progress of each meaningful save,
			// dated; raw events stay in agent.log. A failed publication
			// leaves the earlier dated observation.
			entry := jobs.JobIndexEntry(job)
			entry.LastEventAt, entry.LastMessage = eventAt, eventPreview
			_, _ = jobs.WriteIndexedJob(entry)
		}
		if newSession {
			entry := jobs.JobIndexEntry(job)
			entry.LastEventAt, entry.LastMessage = eventAt, eventPreview
			_, err := jobs.WriteIndexedJob(entry)
			if err == nil {
				err = jobs.IndexSession(job.Spec.Agent, job.Session(), job.CWD)
			}
			if err == nil {
				err = jobs.IndexSessionJob(job.Session(), job.ID, job.CWD)
			}
			if err == nil && beganSession {
				err = jobs.MarkSessionIndexed(job.Session())
			}
			if err != nil {
				job.IndexWarning = "index live session: " + err.Error()
				return store.Save(job)
			}
		}
		return nil
	})
}

func enrichJobResult(res *result.Result, job jobs.Job) error {
	if res.Status == result.StatusFailed {
		res.FinalMessage = nil
	}
	setResultJobMetadata(res, job)
	res.Metadata.ResumeWarning = job.ResumeWarning
	res.Metadata.KeepTerminalEnv = job.Spec.KeepTerminalEnv
	res.Metadata.MessagingEnabled = job.MessagingEnabled
	res.Metadata.Version = cmp.Or(res.Metadata.Version, job.Version, version.Version)
	if res.Metadata.AgentSession == "" {
		res.Metadata.AgentSession = job.Session()
	}
	res.Metadata.MessagePath = job.MessagePath
	res.Metadata.FinalReceived = job.FinalReceived
	if res.Status == result.StatusCapacity && res.Metadata.UsageScope == "" {
		res.Summary = result.CapacitySummary(job.Spec.Agent, res.Metadata.AgentSession)
	}
	if res.Status == result.StatusOutputLimit {
		res.Summary = result.OutputLimitSummary(job.Spec.Agent, res.Metadata.AgentSession)
	}
	if (res.Status == result.StatusAuthRequired || res.Status == result.StatusInterrupted) && res.Metadata.UsageScope == "" {
		res.Summary = result.RecoverySummary(job.Spec.Agent, res.Status, res.Metadata.AgentSession)
	}
	// A running job's message file holds its final message once the target
	// reported completion; terminal results carry their own final message.
	needFinal := res.Status == result.StatusRunning && res.FinalMessage == nil && job.FinalReceived
	if (res.Details == "" || needFinal) && job.MessagePath != "" {
		data, err := os.ReadFile(job.MessagePath)
		if err != nil {
			return err
		}
		text := string(data)
		if res.Details == "" {
			res.Details = executionDetails(text, "")
		}
		if needFinal && text != "" {
			res.FinalMessage = &text
		}
	}
	return nil
}

func addProgress(res *result.Result, job jobs.Job) error {
	progress, err := jobs.ReadProgress(job.LogPath)
	if err != nil {
		return fmt.Errorf("read job %s progress: %w", job.ID, err)
	}
	res.Metadata.LastEventAt = progress.At
	res.Metadata.LastMessage = progress.LastMessage
	return nil
}
