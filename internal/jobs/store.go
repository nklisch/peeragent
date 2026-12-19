package jobs

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/nklisch/peeragent/internal/version"
)

// Status is the persisted lifecycle vocabulary for an asynchronous job.
// Unknown values may still be loaded from disk so older/newer writers remain
// readable; callers must use IsTerminalStatus for terminal membership.
type Status string

const (
	StatusRunning      Status = "running"
	StatusComplete     Status = "complete"
	StatusFailed       Status = "failed"
	StatusCancelled    Status = "cancelled"
	StatusAuthRequired Status = "auth_required"
	StatusInterrupted  Status = "interrupted"
	StatusCapacity     Status = "capacity_exhausted"
	StatusUsageLimited Status = "usage_limited"
	StatusOutputLimit  Status = "output_limit"
)

type InboxSource struct {
	JobID string `json:"job_id"`
	CWD   string `json:"cwd"`
}

type Job struct {
	Version string           `json:"version,omitempty"`
	Worker  *ProcessIdentity `json:"worker,omitempty"`
	// Attempt is the launch attempt that owns the start; Starter the process
	// that reserved it (attempt.go). Both are empty on older records.
	Attempt              string           `json:"attempt,omitempty"`
	Starter              *ProcessIdentity `json:"starter,omitempty"`
	IndexedOnly          bool             `json:"-"`
	IndexWarning         string           `json:"index_warning,omitempty"`
	messagingRecorded    bool
	MessagingEnabled     bool          `json:"messaging_enabled"`
	AgentSession         string        `json:"agent_session,omitempty"`
	ResumeWarning        string        `json:"resume_warning,omitempty"`
	InboxSources         []InboxSource `json:"inbox_sources,omitempty"`
	Branch               string        `json:"branch,omitempty"`
	MessagePath          string        `json:"message_path,omitempty"`
	FinalReceived        bool          `json:"final_received,omitempty"`
	CapacityBackoffUntil *time.Time    `json:"capacity_backoff_until,omitempty"`
	CapacityRetries      int           `json:"capacity_retries,omitempty"`
	ID                   string        `json:"id"`
	Status               Status        `json:"status"`
	CWD                  string        `json:"cwd"`
	Spec                 ExecSpec      `json:"spec"`
	CreatedAt            time.Time     `json:"created_at"`
	UpdatedAt            time.Time     `json:"updated_at"`
	LogPath              string        `json:"log_path"`
	ResultPath           string        `json:"result_path"`
	PromptPath           string        `json:"prompt_path"`
	// Account is the pool account the job's latest attempt runs on.
	Account string `json:"account,omitempty"`
	// SessionAccount is the pool account AgentSession was opened on, set with
	// it once agy opens or resumes the session there; empty for agy's own
	// sign-in. A resume goes to this account.
	SessionAccount string `json:"session_account,omitempty"`
	// StartRevision is the working tree's HEAD when the job launched: where
	// a conversation continuing its work elsewhere looks for what was done.
	StartRevision string `json:"start_revision,omitempty"`
	// Origin is the job that began a resumed session's work, whose prompt is
	// the task a fresh conversation continues.
	Origin *JobRef `json:"origin,omitempty"`
	// Key is the caller's key for this launch: a launch with the same key
	// returns this job instead of starting another.
	Key string `json:"key,omitempty"`
	// ResumeOf is the suspended turn this job resumes.
	ResumeOf *JobRef `json:"resume_of,omitempty"`
	// TurnEnd is the turn's sealed end, written by its worker with the result.
	TurnEnd *TurnEnd `json:"turn_end,omitempty"`
	// Scope is the systemd user scope unit holding the current attempt's target
	// tree, written before the attempt starts so cancellation and dead-worker
	// sealing can stop it by name.
	Scope string `json:"scope,omitempty"`
	// MemoryGuard describes the scope/memory containment active for this job.
	MemoryGuard string `json:"memory_guard,omitempty"`
	// WorkerScopeNote records why a worker stayed outside peerworkers.slice
	// when launched from outside peeragent.slice.
	WorkerScopeNote string `json:"worker_scope_note,omitempty"`
}

// A pointer distinguishes an absent legacy marker from an explicitly disabled
// preamble. Preserve absence when older job metadata is saved for other reasons.
type jobRecord Job
type storedJob struct {
	*jobRecord
	MessagingEnabled *bool `json:"messaging_enabled,omitempty"`
}

type ExecSpec struct {
	NoPreamble      bool          `json:"no_preamble,omitempty"`
	KeepTerminalEnv bool          `json:"keep_terminal_env,omitempty"`
	RetryCapacity   int           `json:"retry_capacity,omitempty"`
	CapacityBackoff time.Duration `json:"capacity_backoff,omitempty"`
	Agent           string        `json:"agent"`
	Access          string        `json:"access"`
	Profile         string        `json:"profile,omitempty"`
	Effort          string        `json:"effort,omitempty"`
	Model           string        `json:"model,omitempty"`
	Resume          string        `json:"resume,omitempty"`
	JSON            bool          `json:"json"`
	FullAccess      bool          `json:"full_access,omitempty"`
	Worktree        bool          `json:"worktree,omitempty"`
	// Account pins a Gemini job to one pool account; ResumeAccount is the
	// account the resumed session lives on, found at launch.
	Account       string `json:"account,omitempty"`
	ResumeAccount string `json:"resume_account,omitempty"`
	// Returns is the kind of report the turn hands back with finish --report.
	Returns string `json:"returns,omitempty"`
}

type Store struct {
	Root          string
	gitDir        string
	gitRoot       string
	records       string
	commonDir     string
	checkout      string
	rootErr       error
	workspaceRoot string
	legacyRoot    string
	absent        bool
	// local marks a job's own folder as a restricted child sees it: its
	// inbox, say, park and finish write only there, under the job lock,
	// without opening the state root's mode guard or catalog.
	local bool
}

// StoreAt is a writer's store for one jobs folder, as a record root names it
// (`peeragent catalog repair|forget --record-root`): it takes the mode guard
// and the job locks like any writer.
func StoreAt(jobsDir string) Store { return Store{Root: filepath.Clean(jobsDir)} }

// LocalStore is the store a job's own child process writes: the folder that
// holds its record and nothing of the shared state root.
func LocalStore(jobsDir string) Store { return Store{Root: jobsDir, local: true} }

// GitDir returns the resolved .git directory for a live Git checkout, or "".
func (s Store) GitDir() string { return s.gitDir }

// Pinned returns a Store fixed directly to a resolved job directory's parent,
// avoiding repeated multi-root os.Stat probes for subsequent reads of that job.
func (s Store) Pinned(jobDir string) Store {
	if jobDir == "" {
		return s
	}
	return Store{Root: filepath.Dir(jobDir), gitDir: s.gitDir, commonDir: s.commonDir, records: s.records, local: s.local}
}

const jobLockTimeout = 5 * time.Second

func NewStore(cwd string) Store {
	return newStore(cwd, "", nil, false)
}

func newStore(cwd string, knownRecords string, buckets map[string]bool, hasRecords bool) Store {
	local := filepath.Join(cwd, ".peeragent", "jobs")
	if _, err := os.Stat(cwd); os.IsNotExist(err) {
		if hasRecords {
			return removedCheckoutStoreWithBuckets(cwd, Store{Root: local}, knownRecords, buckets)
		}
		return removedCheckoutStore(cwd, Store{Root: local})
	}
	checkout, isGit := discoverGitCheckout(cwd)
	if !isGit {
		// Outside Git the folder itself is the checkout: its records live in
		// the user's store like a Git checkout's, so removing the folder (a
		// scratch folder, most often) never takes them. Jobs launched before
		// keep their files in the folder's own .peeragent/jobs.
		// A state folder that cannot hold records (an index failure warns and
		// never stops a launch) leaves them in the folder, as before.
		records := knownRecords
		var err error
		if !hasRecords {
			records, err = recordsRoot()
			if err == nil {
				err = os.MkdirAll(records, 0o700)
			}
		} else if records == "" {
			err = errors.New("records root unavailable")
		}
		if err != nil {
			return Store{Root: local}
		}
		clean := filepath.Clean(cwd)
		return Store{Root: checkoutJobs(records, clean), records: records, checkout: clean, workspaceRoot: local}
	}
	// Bare repositories can report a Git directory even when --show-toplevel fails.
	store := Store{gitDir: checkout.gitDir, gitRoot: filepath.Join(checkout.gitDir, "peeragent", "jobs"), workspaceRoot: local}
	if checkout.top != "" && filepath.IsAbs(checkout.top) {
		store.workspaceRoot = filepath.Join(checkout.top, ".peeragent", "jobs")
	}
	if store.workspaceRoot != local {
		store.legacyRoot = local
	}
	if hasRecords {
		store.records = knownRecords
	} else {
		store.records, store.rootErr = recordsRoot()
	}
	store.checkout = filepath.Dir(filepath.Dir(store.workspaceRoot))
	store.commonDir = checkout.commonDir
	if store.rootErr != nil {
		store.Root = store.gitRoot
		store.gitRoot = ""
	} else {
		store.Root = checkoutJobs(store.records, store.checkout)
	}
	return store
}

func (s Store) roots() []string { return []string{s.Root, s.gitRoot, s.legacyRoot, s.workspaceRoot} }

// JobRef names a job and the folder its record is in.
type JobRef struct {
	ID  string `json:"id"`
	CWD string `json:"cwd"`
}

func (s Store) Create(cwd string, spec ExecSpec, prompt string) (Job, error) {
	return s.CreateWithID("", cwd, spec, prompt)
}

// NewJobID allocates a job id before its record exists, for a launch that must
// record the id elsewhere first (a resume claim, a caller key).
func NewJobID() (string, error) { return newID() }

// CreateWithID creates a job under an id allocated by NewJobID; an empty id
// allocates one.
func (s Store) CreateWithID(id, cwd string, spec ExecSpec, prompt string) (Job, error) {
	if id == "" {
		var err error
		if id, err = newID(); err != nil {
			return Job{}, err
		}
	} else if err := ValidateID(id); err != nil {
		return Job{}, err
	}
	now := time.Now().UTC()
	if s.rootErr != nil {
		return Job{}, s.rootErr
	}
	if s.records != "" {
		catalogued := false
		err := publish(func() error {
			if s.commonDir != "" && filepath.Dir(filepath.Dir(s.gitRoot)) != s.commonDir {
				if err := writeIndexFile(filepath.Join(s.worktreeIndex(), checkoutKey(s.checkout)), []byte(s.checkout)); err != nil {
					return fmt.Errorf("record linked worktree: %w", err)
				}
			}
			return nil
		}, func(sel Selection) error {
			catalogued = true
			if s.commonDir != "" && filepath.Dir(filepath.Dir(s.gitRoot)) != s.commonDir {
				if err := catalogLinkCheckout(sel, s.checkout, checkoutKey(s.commonDir)); err != nil {
					return fmt.Errorf("record linked worktree: %w", err)
				}
			}
			return nil
		})
		if err != nil {
			return Job{}, err
		}
		// The catalog selects due folders by index in the bounded launch
		// pass; the file protocol keeps its walk.
		if !catalogued {
			if err := pruneRecords(s.records, now); err != nil {
				return Job{}, fmt.Errorf("prune job records: %w", err)
			}
		}
	}
	dir := filepath.Join(s.Root, id)
	starter := SelfIdentity()
	job := Job{
		Version:           version.Version,
		Attempt:           NewAttemptID(),
		Starter:           &starter,
		messagingRecorded: true,
		MessagingEnabled:  !spec.NoPreamble,
		AgentSession:      spec.Resume,
		ID:                id,
		Status:            StatusRunning,
		CWD:               cwd,
		Spec:              spec,
		CreatedAt:         now,
		UpdatedAt:         now,
		LogPath:           filepath.Join(dir, "agent.log"),
		ResultPath:        filepath.Join(dir, "result.json"),
		PromptPath:        filepath.Join(dir, "prompt.txt"),
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return Job{}, err
	}
	if err := s.Save(job); err != nil {
		return Job{}, err
	}
	if err := s.WritePrompt(job.ID, prompt); err != nil {
		return Job{}, err
	}
	return job, nil
}

func (s Store) Load(id string) (Job, error) {
	job, _, err := s.LoadWithDir(id)
	return job, err
}

// LoadWithDir loads job metadata and returns the resolved job folder path so
// callers can pin subsequent reads of the same job without re-probing roots.
func (s Store) LoadWithDir(id string) (Job, string, error) {
	dir, err := s.jobDir(id)
	if err != nil {
		return Job{}, "", err
	}
	content, err := ReadFile(filepath.Join(dir, "job.json"))
	if err != nil {
		return Job{}, dir, err
	}
	var job Job
	record := storedJob{jobRecord: (*jobRecord)(&job)}
	if err := json.Unmarshal(content, &record); err != nil {
		return Job{}, dir, err
	}
	job.messagingRecorded = record.MessagingEnabled != nil
	if job.messagingRecorded {
		job.MessagingEnabled = *record.MessagingEnabled
	}
	return job, dir, nil
}

func (s Store) Save(job Job) error {
	dir, err := s.jobDir(job.ID)
	if err != nil {
		return err
	}
	job.UpdatedAt = time.Now().UTC()
	record := storedJob{jobRecord: (*jobRecord)(&job)}
	if job.messagingRecorded || job.MessagingEnabled {
		record.MessagingEnabled = &job.MessagingEnabled
	}
	content, err := json.MarshalIndent(record, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return AtomicWriteFile(filepath.Join(dir, "job.json"), append(content, '\n'), 0o644)
}

func (s Store) SaveGuarded(job Job) (Status, error) {
	prior, err := s.Load(job.ID)
	if err != nil {
		return Status(""), err
	}
	if IsTerminalStatus(prior.Status) && prior.Status != job.Status {
		return prior.Status, nil
	}
	return prior.Status, s.Save(job)
}

func (s Store) WritePrompt(id string, prompt string) error {
	dir, err := s.jobDir(id)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return AtomicWriteFile(filepath.Join(dir, "prompt.txt"), []byte(prompt), 0o644)
}

func (s Store) ReadPrompt(id string) (string, error) {
	dir, err := s.jobDir(id)
	if err != nil {
		return "", err
	}
	content, err := os.ReadFile(filepath.Join(dir, "prompt.txt"))
	if err != nil {
		return "", err
	}
	return string(content), nil
}

func (s Store) WritePID(id string, pid int) error {
	dir, err := s.jobDir(id)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return s.WithJobLockBlocking(id, func() error {
		job, err := s.Load(id)
		if err != nil {
			return err
		}
		identity := IdentifyProcess(pid)
		job.Worker = &identity
		if job.Status == StatusRunning {
			if _, err := WriteIndexedJob(JobIndexEntry(job)); err != nil {
				job.IndexWarning = "index worker identity: " + err.Error()
			}
		}
		if err := s.Save(job); err != nil {
			return err
		}
		return AtomicWriteFile(filepath.Join(dir, "pid"), []byte(strconv.Itoa(pid)+"\n"), 0o644)
	})
}

func (s Store) ReadPID(id string) (int, error) {
	dir, err := s.jobDir(id)
	if err != nil {
		return 0, err
	}
	content, err := os.ReadFile(filepath.Join(dir, "pid"))
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(strings.TrimSpace(string(content)))
}

func (s Store) RemovePID(id string) error {
	dir, err := s.jobDir(id)
	if err != nil {
		return err
	}
	err = os.Remove(filepath.Join(dir, "pid"))
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

// WithJobLock serializes short updates that keep job.json and result.json
// consistent. A kernel lock releases on death; the removable owner file also
// coordinates with older binaries and diagnoses a live holder. It waits a
// bounded time and then fails with ErrLockBusy, which suits a command a person
// or an agent runs; a job's own worker keeps its result with
// WithJobLockBlocking instead.
func (s Store) WithJobLock(id string, fn func() error) error {
	dir, err := s.jobDir(id)
	if err != nil {
		return err
	}
	// A lock never recreates a removed record folder.
	if _, err := os.Stat(dir); errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("lock job %s: %w", id, ErrRecordRemoved)
	}
	if s.local {
		return withFileLock(filepath.Join(dir, "lock"), fn)
	}
	// The mode guard comes before the job lock, so a publication inside fn
	// reuses this hold and activation never waits behind a job lock.
	return WithMode(func(Selection) error {
		return withFileLock(filepath.Join(dir, "lock"), func() error {
			err := fn()
			if err == nil {
				s.publishObservations(id, dir)
			} else {
				takeTouched(dir)
			}
			return err
		})
	})
}

// WithJobLockBlocking is WithJobLock that waits for as long as another live
// process holds the lock: a job's worker uses it for the records that keep its
// result (the process ID at launch, the inbox it carries, its retry state and
// its terminal result). Every holder's critical section is a few file reads and
// writes, and the kernel lock frees when its holder exits, so the wait ends; a
// bounded wait would turn a holder stalled on a loaded machine into a failed
// job. Any other failure, fn's own errors included, returns at once.
func (s Store) WithJobLockBlocking(id string, fn func() error) error {
	for {
		ran := false
		err := s.WithJobLock(id, func() error { ran = true; return fn() })
		if ran || !errors.Is(err, ErrLockBusy) {
			return err
		}
	}
}

// ErrLockBusy is a lock another live process held for the whole bounded wait:
// its kernel lock, which frees only when the holder lets go or exits, or an
// owner file naming a process that is still running.
var ErrLockBusy = errors.New("job lock held by another live process")

type lockBusyError struct {
	path   string
	holder int
}

func (e lockBusyError) Error() string {
	if e.holder == 0 {
		return fmt.Sprintf("acquire job lock %s: timed out after %s", e.path, jobLockTimeout)
	}
	return fmt.Sprintf("acquire job lock %s: timed out after %s (holder pid %d, still running)", e.path, jobLockTimeout, e.holder)
}

func (lockBusyError) Is(target error) bool { return target == ErrLockBusy }

// ErrRecordRemoved is a job whose record folder no longer exists, most often
// because the worktree it lived under was removed. It is an fs.ErrNotExist.
var ErrRecordRemoved error = recordRemoved{}

type recordRemoved struct{}

func (recordRemoved) Error() string        { return "the job's record folder was removed" }
func (recordRemoved) Is(target error) bool { return target == fs.ErrNotExist }

// RecordRemoved says the job's record no longer exists in any of the store's
// places: its folder is gone, or is being removed, or was made again empty by
// a lock or a write racing the removal. Any other answer, one that cannot be
// read included, is false.
func (s Store) RecordRemoved(id string) bool {
	dir, err := s.jobDir(id)
	if err != nil {
		return false
	}
	_, err = os.Stat(filepath.Join(dir, "job.json"))
	return errors.Is(err, fs.ErrNotExist)
}

// WithFileLock runs fn holding the lock at lockPath, as job locks are held.
func WithFileLock(lockPath string, fn func() error) error { return withFileLock(lockPath, fn) }

// TryWithFileLock returns ErrLockBusy immediately while another caller
// holds the lock. A background service can stand by without blocking shutdown.
func TryWithFileLock(lockPath string, fn func() error) error {
	return withFileLockWait(lockPath, 0, fn)
}

// emptyLockStale is how long a lock file may stay empty, while this process
// holds the guard, before it counts as left by a holder that died.
const emptyLockStale = time.Second

func withFileLock(lockPath string, fn func() error) error {
	return withFileLockWait(lockPath, jobLockTimeout, fn)
}

// withFileLockWait is withFileLock with its own wait: incidental maintenance
// passes zero, a nonblocking attempt that rotates past a busy entry.
func withFileLockWait(lockPath string, wait time.Duration, fn func() error) error {
	// The guard inode stays in place: unlinking a kernel-locked inode would
	// let a second opener lock a different inode and enter the same critical section.
	guard, err := os.OpenFile(lockPath+".guard", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer guard.Close()
	deadline := time.Now().Add(wait)
	for {
		acquired, err := tryLockFile(guard)
		if err != nil {
			return err
		}
		if acquired {
			break
		}
		if wait == 0 || time.Now().After(deadline) {
			if wait > 0 && ownedHere(lockPath) {
				// Waiting longer could wait on this process itself.
				return fmt.Errorf("acquire job lock %s: timed out after %s; this process holds it", lockPath, jobLockTimeout)
			}
			// Only a live process holds a kernel lock.
			return lockBusyError{path: lockPath}
		}
		time.Sleep(10 * time.Millisecond)
	}
	var emptySince time.Time
	for {
		file, err := os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			if _, err := file.Write(selfLockOwnerBytes()); err != nil {
				_ = file.Close()
				_ = os.Remove(lockPath)
				return err
			}
			if err := file.Close(); err != nil {
				_ = os.Remove(lockPath)
				return err
			}
			defer os.Remove(lockPath)
			if err := writeRevision(guard); err != nil {
				return err
			}
			return fn()
		}
		if !lockBusy(err) {
			return err
		}
		// Only a proven dead owner is recoverable. The kernel guard serializes
		// stale-file removal so two recoverers cannot unlink a new holder.
		data, readErr := os.ReadFile(lockPath)
		if os.IsNotExist(readErr) {
			continue
		}
		if readErr != nil {
			return readErr
		}
		var owner ProcessIdentity
		if json.Unmarshal(data, &owner) != nil {
			owner.PID, _ = strconv.Atoi(strings.TrimSpace(string(data)))
		}
		// A holder writes its identity right after creating the file; one that
		// stays empty was left by a holder that died in between.
		stale := owner.Gone()
		if len(data) == 0 {
			if emptySince.IsZero() {
				emptySince = time.Now()
			}
			stale = time.Since(emptySince) > emptyLockStale
		}
		if stale {
			if err := os.Remove(lockPath); err != nil && !os.IsNotExist(err) {
				return err
			}
			continue
		}
		if time.Now().After(deadline) {
			if owner.PID > 1 && owner.PID != os.Getpid() {
				// The owner file names a process that is still running.
				return lockBusyError{path: lockPath, holder: owner.PID}
			}
			return fmt.Errorf("acquire job lock %s: timed out after %s (holder pid %d); remove the stale lock file manually if its identity cannot be checked", lockPath, jobLockTimeout, owner.PID)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// ownedHere says the lock's owner file names this process: most often a lock
// taken again inside its own critical section, which no wait ends.
func ownedHere(lockPath string) bool {
	data, err := os.ReadFile(lockPath)
	if err != nil {
		return false
	}
	var owner ProcessIdentity
	return json.Unmarshal(data, &owner) == nil && owner.PID == os.Getpid()
}

func (s Store) jobDir(id string) (string, error) {
	if err := ValidateID(id); err != nil {
		return "", err
	}
	primary := filepath.Join(s.Root, id)
	if s.workspaceRoot == "" && s.legacyRoot == "" {
		return primary, nil
	}
	// Keep each job in its original folder, including locks held by older workers.
	for _, root := range s.roots() {
		if root == "" {
			continue
		}
		dir := filepath.Join(root, id)
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			return dir, err
		}
	}
	return primary, nil
}

func newID() (string, error) {
	var suffix [4]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return "", err
	}
	return time.Now().UTC().Format("20060102T150405Z") + "-" + hex.EncodeToString(suffix[:]), nil
}

// WritePrivateFile syncs the new contents before replacing a private pool
// record. A rename alone can leave an empty file across a sudden restart.
func WritePrivateFile(path string, content []byte) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".pending-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(content)
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err := replaceFile(f.Name(), path); err != nil {
		return err
	}
	return SyncDir(dir)
}

func AtomicWriteFile(path string, content []byte, perm os.FileMode) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, content, perm); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := replaceFile(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// IsTerminalStatus is the authoritative persisted terminal-state membership
// check. Unknown values intentionally remain non-terminal so a newer writer
// cannot be accidentally overwritten by an older process.
func IsTerminalStatus(status Status) bool {
	switch status {
	case StatusComplete, StatusFailed, StatusCancelled, StatusCapacity, StatusUsageLimited, StatusOutputLimit, StatusAuthRequired, StatusInterrupted:
		return true
	default:
		return false
	}
}

// Session retains compatibility with jobs written before agent_session was explicit.
func (j Job) Session() string {
	if j.AgentSession != "" {
		return j.AgentSession
	}
	return j.Spec.Resume
}

const LegacyMessagingWarning = "this job started before messaging; it will see replies only on --resume"

func (j Job) MessagingWarning() string {
	if j.MessagingEnabled {
		return ""
	}
	if j.Spec.NoPreamble {
		return "this job started without a messaging preamble; it will see replies only on --resume"
	}
	return LegacyMessagingWarning
}
