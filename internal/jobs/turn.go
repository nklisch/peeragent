package jobs

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// A turn's end, in one closed vocabulary. A follower acts on the kind alone:
// a suspended turn is resumed once when its wait set ends; every other kind is
// the hand-off.
const (
	TurnSuspended = "suspended"
	TurnFinished  = "finished"
	// TurnUnfinished is a normal exit that is no hand-back: the report its
	// launch declared is missing, or jobs it submitted still run.
	TurnUnfinished = "unfinished"
	TurnCanceled   = "canceled"
	TurnLimited    = "limited"
	TurnFailed     = "failed"
)

// Wait set modes:
//   - WaitAll ("all", default): wake on the first required failure (a heavy job
//     whose command ended other than 0 or was lost, or a wait:FOLDER member with
//     "never"), otherwise when every required member has ended. Turns parked
//     under earlier releases already hold "all" and inherit this rule on their
//     follower's next start.
//   - WaitEvery ("every", set by `park --all`): wait until every required member
//     has ended even if one fails.
//   - WaitFirst ("first", set by `park --first`): wake at the first member to end.
const (
	WaitAll   = "all"
	WaitEvery = "every"
	WaitFirst = "first"
)

// The files a turn writes in its own job folder. A record outside job.json so
// park and finish never race the worker's own saves of job.json.
const (
	waitSetFile = "wait-set.json"
	reportFile  = "report.json"
	resumeFile  = "resume.json"
)

// WaitMember is one handle a turn registered with park, as its runner named it
// when park checked it.
type WaitMember struct {
	// Kind is the handle's owner: heavy or a wait folder.
	Kind string `json:"kind"`
	// Handle is a job number or an absolute folder path.
	Handle string `json:"handle"`
	// Given is the handle as the turn typed it, when that differs (an exit
	// file, a pid:PID client).
	Given string `json:"given,omitempty"`
	// JobID is heavy's job id, matched against the turn's live jobs at its end.
	JobID    string `json:"job_id,omitempty"`
	Required bool   `json:"required"`
	// State is the runner's state when park checked it; Ended says it had
	// already ended then, so it counts at once.
	State string `json:"state,omitempty"`
	Ended bool   `json:"ended,omitempty"`
	// WriterProcess holds the verified identity of a wait folder's outside
	// writer process recorded at park time, guarding against PID reuse.
	WriterProcess *ProcessIdentity `json:"writer_process,omitempty"`
}

// WaitSet is what a turn waits on when it ends: one mode for the whole set and
// a required flag a member.
type WaitSet struct {
	Version int          `json:"version"`
	Mode    string       `json:"mode"`
	Members []WaitMember `json:"members"`
}

// Has reports whether the set already holds this runner's handle.
func (w WaitSet) Has(kind, handle string) bool {
	for _, member := range w.Members {
		if member.Kind == kind && member.Handle == handle {
			return true
		}
	}
	return false
}

// TurnReport is the report a turn finished with, of the kind its launch
// declared, kept in the job record so it outlives the file it was read from.
type TurnReport struct {
	Kind string    `json:"kind"`
	Path string    `json:"path,omitempty"`
	Text string    `json:"text"`
	At   time.Time `json:"at"`
}

// LiveJob is a runner's job still live at a turn's end that the turn submitted
// and left outside its wait set.
type LiveJob struct {
	Kind    string `json:"kind"`
	Job     string `json:"job"`
	State   string `json:"state,omitempty"`
	Command string `json:"command,omitempty"`
}

// TurnEnd is a turn's sealed end. A suspended turn carries its wait set; a
// finished one the report it declared, if any. Unwatched lists live jobs the
// turn left outside its set, for the follower to add with park --job or leave:
// nothing resumes or cancels on them.
type TurnEnd struct {
	Kind      string      `json:"kind"`
	Report    *TurnReport `json:"report,omitempty"`
	WaitSet   *WaitSet    `json:"wait_set,omitempty"`
	Unwatched []LiveJob   `json:"unwatched,omitempty"`
	// LiveUnknown says heavy did not answer when the turn ended, so an empty
	// Unwatched does not mean that nothing runs.
	LiveUnknown bool `json:"live_unknown,omitempty"`
	// Reason says why an unfinished turn is not a hand-back.
	Reason   string    `json:"reason,omitempty"`
	SealedAt time.Time `json:"sealed_at"`
}

// ResumeClaim is the one resume of a suspended turn: the session and the
// sealed turn are its unique key, and the resume's job id is recorded with it
// before that job is spawned. A follower finding a claim follows its job; a
// claim whose claimer is gone and whose job never started is taken over by
// starting that job.
type ResumeClaim struct {
	Session   string           `json:"session"`
	Turn      string           `json:"turn"`
	Job       string           `json:"job"`
	CWD       string           `json:"cwd"`
	Fresh     bool             `json:"fresh,omitempty"`
	Manual    bool             `json:"manual,omitempty"`
	Claimer   *ProcessIdentity `json:"claimer,omitempty"`
	ClaimedAt time.Time        `json:"claimed_at"`
	// Failed says why the claimed resume could not start; the turn is not
	// resumed again.
	Failed string `json:"failed,omitempty"`
}

// Continuation names how a suspended turn went on: its resume claim when one
// exists, or the earliest later job of its session for older turns resumed
// before manual resumes wrote a claim.
type Continuation struct {
	Claim       *ResumeClaim
	ContinuedBy *JobRef
}

// JobID returns the continuing job's ID, or "" when the turn has not gone on.
func (c Continuation) JobID() string {
	if c.Claim != nil {
		return c.Claim.Job
	}
	if c.ContinuedBy != nil {
		return c.ContinuedBy.ID
	}
	return ""
}

var reportKind = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)

// ValidateReportKind refuses a return kind that is not one short lower-case word.
func ValidateReportKind(kind string) error {
	if !reportKind.MatchString(kind) {
		return fmt.Errorf("a return kind is one lower-case word (letters, digits, -), such as handoff; got %q", kind)
	}
	return nil
}

func (s Store) turnFile(id, name string) (string, error) {
	dir, err := s.jobDir(id)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, name), nil
}

func readTurnFile(path string, into any) (bool, error) {
	data, err := ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err := json.Unmarshal(data, into); err != nil {
		return false, fmt.Errorf("decode %s: %w", filepath.Base(path), err)
	}
	return true, nil
}

func writeTurnFile(path string, value any) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	return AtomicWriteFile(path, append(data, '\n'), 0o600)
}

// ReadWaitSet is the wait set a turn registered so far, nil when it parked on nothing.
func (s Store) ReadWaitSet(id string) (*WaitSet, error) {
	path, err := s.turnFile(id, waitSetFile)
	if err != nil {
		return nil, err
	}
	var set WaitSet
	found, err := readTurnFile(path, &set)
	if err != nil || !found {
		return nil, err
	}
	return &set, nil
}

// WriteWaitSet replaces a turn's wait set; the caller holds the job lock.
func (s Store) WriteWaitSet(id string, set WaitSet) error {
	path, err := s.turnFile(id, waitSetFile)
	if err != nil {
		return err
	}
	set.Version = 1
	return writeTurnFile(path, set)
}

// ClearWaitSet drops a turn's wait set when it finishes instead.
func (s Store) ClearWaitSet(id string) error {
	path, err := s.turnFile(id, waitSetFile)
	if err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// ReadReport is the report a turn finished with, nil when it declared none.
func (s Store) ReadReport(id string) (*TurnReport, error) {
	path, err := s.turnFile(id, reportFile)
	if err != nil {
		return nil, err
	}
	var report TurnReport
	found, err := readTurnFile(path, &report)
	if err != nil || !found {
		return nil, err
	}
	return &report, nil
}

// WriteReport records a turn's report; the caller holds the job lock.
func (s Store) WriteReport(id string, report TurnReport) error {
	path, err := s.turnFile(id, reportFile)
	if err != nil {
		return err
	}
	return writeTurnFile(path, report)
}

// ReadResumeClaim is a suspended turn's resume claim, nil while unclaimed.
func (s Store) ReadResumeClaim(id string) (*ResumeClaim, error) {
	path, err := s.turnFile(id, resumeFile)
	if err != nil {
		return nil, err
	}
	var claim ResumeClaim
	found, err := readTurnFile(path, &claim)
	if err != nil || !found {
		return nil, err
	}
	return &claim, nil
}

// ErrClaimed is a resume claim another follower already holds.
var ErrClaimed = errors.New("the turn's resume is already claimed")

// ClaimResume runs under the same job lock as cancellation and manual resumes.
// Publish by rename so unlocked readers and recovery after a kill always see
// either no claim or a complete claim.
func (s Store) ClaimResume(id string, claim ResumeClaim) error {
	path, err := s.turnFile(id, resumeFile)
	if err != nil {
		return err
	}
	if _, err := os.Stat(path); err == nil {
		return ErrClaimed
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return writeTurnFile(path, claim)
}

// ReplaceResumeClaim rewrites a claim the caller has proven abandoned (its
// claimer gone and its job never created or started) or marks it failed; the
// caller holds the job lock.
func (s Store) ReplaceResumeClaim(id string, claim ResumeClaim) error {
	path, err := s.turnFile(id, resumeFile)
	if err != nil {
		return err
	}
	return writeTurnFile(path, claim)
}

// ClearResumeClaim removes a claim naming job when its claimer died before
// creating that job, so the turn can be claimed again; the caller holds the
// job lock.
func (s Store) ClearResumeClaim(id, job string) error {
	claim, err := s.ReadResumeClaim(id)
	// Cancellation spends the claim without changing the job ID. A follower
	// that read it before the cancel must leave that decision in place.
	if err != nil || claim == nil || claim.Job != job || claim.Failed != "" {
		return err
	}
	path, err := s.turnFile(id, resumeFile)
	if err != nil {
		return err
	}
	return os.Remove(path)
}

// FindContinuation returns how a suspended turn went on: the resume claim
// first, falling back to session order only when there is no claim.
// sessionRefs lists the session's jobs when no claim exists; pass nil to read
// SessionIndex read-only.
func (s Store) FindContinuation(job Job, sessionRefs func(session string) ([]JobRef, error)) (Continuation, error) {
	claim, err := s.ReadResumeClaim(job.ID)
	if err != nil {
		return Continuation{}, err
	}
	return FindContinuationWithClaim(job, claim, sessionRefs)
}

// FindContinuationWithClaim applies the same rule when the caller already read
// the claim (for example, a lock-free observation).
func FindContinuationWithClaim(job Job, claim *ResumeClaim, sessionRefs func(session string) ([]JobRef, error)) (Continuation, error) {
	if claim != nil {
		return Continuation{Claim: claim}, nil
	}
	later, err := inferContinuationBySessionOrder(job, sessionRefs)
	if err != nil {
		return Continuation{}, err
	}
	return Continuation{ContinuedBy: later}, nil
}

// inferContinuationBySessionOrder finds the earliest later job of a suspended,
// unclaimed turn's session for turns resumed before manual resumes wrote a
// claim.
//
// End condition: delete this inference once `peeragent list --parked` shows no
// suspended turn older than the release that writes manual resume claims.
func inferContinuationBySessionOrder(job Job, sessionRefs func(session string) ([]JobRef, error)) (*JobRef, error) {
	session := job.Session()
	if session == "" {
		return nil, nil
	}
	var (
		refs []JobRef
		err  error
	)
	if sessionRefs != nil {
		refs, err = sessionRefs(session)
	} else {
		refs, _, err = SessionIndex(session)
	}
	if err != nil {
		return nil, err
	}
	var next *JobRef
	var nextAt time.Time
	jobSecond, _, _ := strings.Cut(job.ID, "-")
	for i, ref := range refs {
		if ref.ID == job.ID {
			continue
		}
		// A job id begins with its UTC launch second: an earlier second is an
		// earlier launch, and within one second the records' times decide.
		refSecond, _, _ := strings.Cut(ref.ID, "-")
		if refSecond < jobSecond {
			continue
		}
		later, err := NewStore(ref.CWD).Load(ref.ID)
		if err != nil {
			if refSecond == jobSecond {
				continue
			}
			later.CreatedAt = job.CreatedAt.Add(time.Second)
		}
		if !later.CreatedAt.After(job.CreatedAt) {
			continue
		}
		if next == nil || later.CreatedAt.Before(nextAt) {
			refCopy := refs[i]
			next, nextAt = &refCopy, later.CreatedAt
		}
	}
	return next, nil
}

// DeriveTurnEnd is a terminal job's turn end: the sealed one when its worker
// sealed it, otherwise read from the files the turn wrote, so a job whose
// worker predates sealing still reads the same. A running job has none.
func (s Store) DeriveTurnEnd(job Job) (*TurnEnd, error) {
	if job.TurnEnd != nil {
		return job.TurnEnd, nil
	}
	if !IsTerminalStatus(job.Status) {
		return nil, nil
	}
	set, err := s.ReadWaitSet(job.ID)
	if err != nil {
		return nil, err
	}
	report, err := s.ReadReport(job.ID)
	if err != nil {
		return nil, err
	}
	return EndOfTurn(job.Status, job.Spec.Returns, set, report, job.UpdatedAt), nil
}

// EndOfTurn names a turn's end from its terminal status and what it registered.
// A turn that parked and then finished is finished: finish drops the set.
// returns is the kind of report its launch declared, if any.
func EndOfTurn(status Status, returns string, set *WaitSet, report *TurnReport, at time.Time) *TurnEnd {
	end := &TurnEnd{Report: report, SealedAt: at.UTC()}
	switch status {
	case StatusComplete:
		if report == nil && set != nil && len(set.Members) > 0 {
			end.Kind = TurnSuspended
			end.WaitSet = set
		} else {
			end.Kind = TurnFinished
			if returns != "" && report == nil {
				end.unfinished("it handed back no " + returns + " report (peeragent finish --report)")
			}
		}
	case StatusCancelled:
		end.Kind = TurnCanceled
	case StatusCapacity, StatusUsageLimited, StatusOutputLimit, StatusAuthRequired:
		end.Kind = TurnLimited
	default:
		end.Kind = TurnFailed
	}
	if end.Kind != TurnSuspended && set != nil && len(set.Members) > 0 {
		// The registered set stays readable on a turn that did not suspend.
		end.WaitSet = set
	}
	return end
}

func (e *TurnEnd) unfinished(reason string) {
	if e.Kind != TurnFinished && e.Kind != TurnUnfinished {
		return
	}
	e.Kind = TurnUnfinished
	if e.Reason != "" {
		reason = e.Reason + "; " + reason
	}
	e.Reason = reason
}

// LeaveLive records the live jobs the turn left outside its wait set; known is
// false when their runner did not answer. A turn whose own work still runs did
// not finish.
func (e *TurnEnd) LeaveLive(set *WaitSet, live []LiveJob, known bool) {
	e.Unwatched, e.LiveUnknown = UnwatchedJobs(set, live), !known
	if n := len(e.Unwatched); n > 0 {
		e.unfinished(fmt.Sprintf("%d job(s) it submitted still run", n))
	}
}

// Unread records that what the turn registered could not be read.
func (e *TurnEnd) Unread(err error) {
	e.unfinished("its record could not be read: " + err.Error())
}

// UnwatchedJobs are the live jobs the turn submitted that its wait set leaves out.
func UnwatchedJobs(set *WaitSet, live []LiveJob) []LiveJob {
	var out []LiveJob
	for _, job := range live {
		watched := false
		if set != nil {
			for _, member := range set.Members {
				if member.Kind == job.Kind && (member.Handle == job.Job || member.JobID == job.Job) {
					watched = true
					break
				}
			}
		}
		if !watched {
			out = append(out, job)
		}
	}
	return out
}

// TrimmedReport is a report's text cut to max bytes on a line boundary, for receipts.
func TrimmedReport(text string, max int) string {
	text = strings.TrimSpace(text)
	if len(text) <= max {
		return text
	}
	cut := strings.LastIndex(text[:max], "\n")
	if cut <= 0 {
		cut = max
	}
	return text[:cut] + "\n…"
}
