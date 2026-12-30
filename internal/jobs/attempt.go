package jobs

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
)

// A launch attempt names one try at starting a job's worker. The starting
// process records the attempt and its own identity (Starter) in the job's
// first record, so a launcher that dies leaves a named attempt to settle.
// The worker is registered by a conditional write under the job lock, from
// the child itself before it runs the agent and from the parent once it has
// the child's PID: the first valid registration wins, an identical one is
// accepted, and a child of a failed, abandoned or superseded attempt is
// refused and exits without running.

// ErrAttemptSuperseded refuses a registration the job no longer accepts.
var ErrAttemptSuperseded = errors.New("this launch attempt no longer owns the job")

// NewAttemptID allocates a launch attempt ID.
func NewAttemptID() string {
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		return strconv.Itoa(os.Getpid())
	}
	return hex.EncodeToString(b[:])
}

// SelfIdentity is this process's identity.
func SelfIdentity() ProcessIdentity { return IdentifyProcess(os.Getpid()) }

// sameProcess compares two identities of one process: the PID and, where both
// sides recorded them, the boot and start time.
func sameProcess(a, b ProcessIdentity) bool {
	if a.PID != b.PID {
		return false
	}
	if a.BootID != "" && b.BootID != "" && a.BootID != b.BootID {
		return false
	}
	return a.StartTime == "" || b.StartTime == "" || a.StartTime == b.StartTime
}

// RegisterWorker records worker as the job's worker for attempt. It accepts
// only the job's current attempt, before any terminal result, with no other
// worker registered; the same worker registering twice is accepted.
func (s Store) RegisterWorker(id, attempt string, worker ProcessIdentity) error {
	return s.registerWorker(id, attempt, worker, false)
}

// RegisterWorkerWithLock registers worker and marks that it holds worker.lock
// for its entire lifetime.
func (s Store) RegisterWorkerWithLock(id, attempt string, worker ProcessIdentity) error {
	return s.registerWorker(id, attempt, worker, true)
}

// MarkWorkerLock marks an already-started job (such as one launched without an
// attempt id) as holding worker.lock.
func (s Store) MarkWorkerLock(id string) error {
	return s.WithJobLockBlocking(id, func() error {
		job, err := s.Load(id)
		if err != nil || IsTerminalStatus(job.Status) || job.WorkerLock {
			return err
		}
		job.WorkerLock = true
		return s.Save(job)
	})
}

func (s Store) registerWorker(id, attempt string, worker ProcessIdentity, hasLock bool) error {
	dir, err := s.jobDir(id)
	if err != nil {
		return err
	}
	return s.WithJobLockBlocking(id, func() error {
		job, err := s.Load(id)
		if err != nil {
			return err
		}
		if job.Attempt == attempt && job.Worker != nil && sameProcess(*job.Worker, worker) {
			// Its own registration was first; it may even have finished, and
			// a quick worker is no failed launch. Still record WorkerLock / PIDNS
			// when the child itself confirms its lifetime lock while running.
			if hasLock && !job.WorkerLock && !IsTerminalStatus(job.Status) {
				job.WorkerLock = true
				if worker.PIDNS != "" && job.Worker.PIDNS == "" {
					updated := *job.Worker
					updated.PIDNS = worker.PIDNS
					job.Worker = &updated
				}
				return s.Save(job)
			}
			return nil
		}
		if IsTerminalStatus(job.Status) || job.Attempt != attempt {
			return ErrAttemptSuperseded
		}
		if job.Worker != nil {
			return ErrAttemptSuperseded
		}
		job.Worker = &worker
		if hasLock {
			job.WorkerLock = true
		}
		if job.Status == StatusRunning {
			if _, err := WriteIndexedJob(JobIndexEntry(job)); err != nil {
				job.IndexWarning = "index worker identity: " + err.Error()
			}
		}
		if err := s.Save(job); err != nil {
			return err
		}
		return AtomicWriteFile(filepath.Join(dir, "pid"), []byte(strconv.Itoa(worker.PID)+"\n"), 0o644)
	})
}

// ReserveAttempt gives a created but unstarted job a fresh attempt owned by
// this process, under the job lock, after check accepts the current record
// (no attached worker, no live starter, no winner). A previous attempt's
// late child then fails registration.
func (s Store) ReserveAttempt(id string, check func(Job) error) (Job, error) {
	var out Job
	err := s.WithJobLockBlocking(id, func() error {
		job, err := s.Load(id)
		if err != nil {
			return err
		}
		if err := check(job); err != nil {
			return err
		}
		self := SelfIdentity()
		job.Attempt, job.Starter = NewAttemptID(), &self
		if err := s.Save(job); err != nil {
			return err
		}
		out = job
		return nil
	})
	return out, err
}

// StartState classifies a running job's start.
type StartState string

const (
	// StartRegistered: a worker is registered (check it with WorkerGone).
	StartRegistered StartState = "registered"
	// StartPending: no worker yet and the starter is alive or unknown.
	StartPending StartState = "starting"
	// StartAbandoned: no worker and the starter is provably gone.
	StartAbandoned StartState = "abandoned"
	// StartLegacy: no worker, no starter: an older binary's start, which
	// needs inspection, never an age cutoff.
	StartLegacy StartState = "legacy"
)

// StartOf classifies job's start from its record and the pid file.
func (s Store) StartOf(job Job) StartState {
	if job.Worker != nil {
		return StartRegistered
	}
	if _, err := s.ReadPID(job.ID); err == nil {
		return StartRegistered
	}
	if job.Starter == nil {
		return StartLegacy
	}
	if job.Starter.Gone() {
		return StartAbandoned
	}
	return StartPending
}

// resultLockPath is the external guard for a job's terminal winner and its
// sources: 256 persistent lock files, keyed by the first hash byte.
func resultLockPath(root, id string) string {
	return filepath.Join(root, "index", "result-locks", sha256Hex(id)[:2])
}

func sandboxDenied(err error) bool {
	return errors.Is(err, fs.ErrPermission) || errors.Is(err, syscall.EROFS)
}

// WithResultLock runs fn under the external guard for a job's terminal
// winner and its sources (index/result-locks/<first byte of SHA-256(id)>),
// taken after the job lock where the job folder exists. It serializes the
// contenders a job lock cannot: a result kept after the folder vanished and
// archive expiry. A process that cannot open the guard (a sandbox, an
// unusable state root) runs fn unguarded, as its index publications already
// fail with a warning.
func WithResultLock(id string, blocking bool, fn func() error) error {
	root, err := stateRoot()
	if err != nil {
		return fn()
	}
	path := resultLockPath(root, id)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fn()
	}
	for {
		ran := false
		err := withFileLock(path, func() error { ran = true; return fn() })
		if ran || !blocking || !errors.Is(err, ErrLockBusy) {
			if !ran && err != nil && !errors.Is(err, ErrLockBusy) && sandboxDenied(err) {
				return fn()
			}
			return err
		}
	}
}

// WithTerminalLock is the job lock and then the result guard, the order every
// path that commits a terminal winner takes.
func (s Store) WithTerminalLock(id string, blocking bool, fn func() error) error {
	locked := func() error {
		return WithResultLock(id, blocking, fn)
	}
	if blocking {
		return s.WithJobLockBlocking(id, locked)
	}
	return s.WithJobLock(id, locked)
}
