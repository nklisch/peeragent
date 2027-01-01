package app

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/nklisch/peeragent/internal/agent"
	"github.com/nklisch/peeragent/internal/input"
	"github.com/nklisch/peeragent/internal/jobs"
	"github.com/nklisch/peeragent/internal/result"
)

// Exit codes of `peeragent wait`: the hand-off of a finished turn, a turn that
// ended without finishing (failed, canceled or limited), and a resume that
// could not start.
const (
	WaitExitFinished = 0
	WaitExitStopped  = 1
	WaitExitRefused  = 4
)

// A Codex resume retries a usage or capacity stop this many times unless the
// suspended job's launch chose its own count.
const defaultResumeRetryCapacity = 3

// The longest report a turn keeps in its record; a longer file is refused,
// naming the limit, since a report is read by an orchestrator, not archived.
const maxReportBytes = 256 << 10

// How often a follower reads a running turn, and how long tell and --cancel
// wait on a claimer still creating the resume it claimed.
var (
	followInterval   = 2 * time.Second
	claimerPatience  = 30 * time.Second
	claimerPollEvery = time.Second
	followRetryPause = 2 * time.Second
)

// ParkRequest registers handles in a turn's wait set: the current turn's
// (inside a peer turn, Store and JobID from its environment) or, with Follower,
// a suspended turn's sealed set, which its follower adds to before the resume.
type ParkRequest struct {
	Store    jobs.Store
	JobID    string
	Follower bool
	Handles  []string
	Optional []string
	First    bool
	All      bool
}

// ParkReceipt is what park registered: the whole set after it, and how many
// members had already ended, which count at once.
type ParkReceipt struct {
	JobID   string            `json:"job_id"`
	Mode    string            `json:"mode"`
	Members []jobs.WaitMember `json:"members"`
	Added   int               `json:"added"`
	Ended   int               `json:"ended"`
	Failed  int               `json:"failed,omitempty"`
	Sealed  bool              `json:"sealed,omitempty"`
}

// Park checks each handle with its runner, then adds it to the wait set. A
// turn that already finished with a report cannot park; a sealed set takes
// members only until its resume is claimed.
func (s *Service) Park(ctx context.Context, req ParkRequest) (ParkReceipt, error) {
	if req.First && req.All {
		return ParkReceipt{}, errors.New("park takes at most one of --first and --all")
	}
	job, err := req.Store.Load(req.JobID)
	if err != nil {
		return ParkReceipt{}, fmt.Errorf("load job %s: %w", req.JobID, err)
	}
	optional := map[string]bool{}
	var raw []string
	for _, handle := range req.Optional {
		optional[strings.TrimSpace(handle)] = true
		raw = append(raw, handle)
	}
	for _, handle := range req.Handles {
		if !optional[strings.TrimSpace(handle)] {
			raw = append(raw, handle)
		}
	}
	if len(raw) == 0 {
		return ParkReceipt{}, errors.New("park names at least one handle: heavy:JOB_ID, a job number, an exit file, pid:PID or wait:FOLDER")
	}
	var handles []RunnerHandle
	for _, each := range raw {
		handle, err := ParseRunnerHandle(each)
		if err != nil {
			return ParkReceipt{}, err
		}
		handles = append(handles, handle)
	}
	selfScope := ""
	workerPID := 0
	if !req.Follower {
		selfScope = currentScopeUnit()
		if job.Worker != nil {
			workerPID = job.Worker.PID
		}
	}
	members, err := checkHandlesForScope(ctx, job.CWD, handles, selfScope, workerPID, !req.Follower)
	if err != nil {
		return ParkReceipt{}, err
	}
	for i := range members {
		members[i].Required = !optional[strings.TrimSpace(handles[i].Given)]
	}
	receipt := ParkReceipt{JobID: req.JobID}
	err = jobs.Patiently(ctx, func() error {
		return req.Store.WithJobLock(req.JobID, func() error {
			current, err := req.Store.Load(req.JobID)
			if err != nil {
				return err
			}
			var set jobs.WaitSet
			if req.Follower {
				end, err := req.Store.DeriveTurnEnd(current)
				if err != nil {
					return err
				}
				if end == nil || end.Kind != jobs.TurnSuspended || end.WaitSet == nil {
					return fmt.Errorf("job %s is not a suspended turn; park --job adds to the wait set of a turn that ended suspended", req.JobID)
				}
				if claim, err := req.Store.ReadResumeClaim(req.JobID); err != nil || claim != nil {
					if err != nil {
						return err
					}
					return fmt.Errorf("job %s was already resumed as job %s; its wait set is closed", req.JobID, claim.Job)
				}
				set = *end.WaitSet
				receipt.Sealed = true
				receipt.Added = mergeMembers(&set, members, req.First, req.All)
				sealed := *end
				sealed.WaitSet = &set
				current.TurnEnd = &sealed
				if err := req.Store.WriteWaitSet(req.JobID, set); err != nil {
					return err
				}
				if err := req.Store.Save(current); err != nil {
					return err
				}
			} else {
				if report, err := req.Store.ReadReport(req.JobID); err != nil || report != nil {
					if err != nil {
						return err
					}
					return errors.New("this turn already finished with its report; a turn either parks or finishes")
				}
				prior, err := req.Store.ReadWaitSet(req.JobID)
				if err != nil {
					return err
				}
				if prior != nil {
					set = *prior
				}
				receipt.Added = mergeMembers(&set, members, req.First, req.All)
				if err := req.Store.WriteWaitSet(req.JobID, set); err != nil {
					return err
				}
			}
			receipt.Mode, receipt.Members = set.Mode, set.Members
			for _, member := range set.Members {
				if member.Ended {
					receipt.Ended++
					if member.Required && memberStateFailed(member) {
						receipt.Failed++
					}
				}
			}
			return nil
		})
	})
	return receipt, err
}

// mergeMembers adds members not already in the set and returns how many it
// added; a member parked again keeps the latest required flag. --first makes
// the whole set wake at its first member's end; --all waits for every required
// member even if one fails.
func mergeMembers(set *jobs.WaitSet, members []jobs.WaitMember, first, all bool) int {
	if first {
		set.Mode = jobs.WaitFirst
	} else if all {
		set.Mode = jobs.WaitEvery
	}
	if set.Mode == "" {
		set.Mode = jobs.WaitAll
	}
	added := 0
	for _, member := range members {
		replaced := false
		for i := range set.Members {
			if set.Members[i].Kind == member.Kind && set.Members[i].Handle == member.Handle {
				set.Members[i] = member
				replaced = true
				break
			}
		}
		if !replaced {
			set.Members = append(set.Members, member)
			added++
		}
	}
	return added
}

// FinishReceipt is what finish recorded.
type FinishReceipt struct {
	JobID   string          `json:"job_id"`
	Report  jobs.TurnReport `json:"report"`
	Dropped int             `json:"dropped_wait_set,omitempty"`
}

// Finish records the report the turn hands back, of the kind its launch
// declared (report when it declared none), and drops any wait set: a turn that
// finishes is the hand-off.
func (s *Service) Finish(store jobs.Store, id, path string) (FinishReceipt, error) {
	job, err := store.Load(id)
	if err != nil {
		return FinishReceipt{}, fmt.Errorf("load job %s: %w", id, err)
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return FinishReceipt{}, err
	}
	info, err := os.Stat(abs)
	if err != nil {
		return FinishReceipt{}, fmt.Errorf("read report: %w", err)
	}
	if info.Size() > maxReportBytes {
		return FinishReceipt{}, fmt.Errorf("report %s is %d bytes; a report is at most %d bytes: keep detail in files it names", abs, info.Size(), maxReportBytes)
	}
	text, err := os.ReadFile(abs)
	if err != nil {
		return FinishReceipt{}, fmt.Errorf("read report: %w", err)
	}
	if strings.TrimSpace(string(text)) == "" {
		return FinishReceipt{}, fmt.Errorf("report %s is empty", abs)
	}
	kind := job.Spec.Returns
	if kind == "" {
		kind = "report"
	}
	receipt := FinishReceipt{JobID: id, Report: jobs.TurnReport{Kind: kind, Path: abs, Text: string(text), At: time.Now().UTC()}}
	err = jobs.Patiently(context.Background(), func() error {
		return store.WithJobLock(id, func() error {
			set, err := store.ReadWaitSet(id)
			if err != nil {
				return err
			}
			if set != nil {
				receipt.Dropped = len(set.Members)
				if err := store.ClearWaitSet(id); err != nil {
					return err
				}
			}
			return store.WriteReport(id, receipt.Report)
		})
	})
	return receipt, err
}

// TurnRecord adds what a turn registered to a job's result: its sealed end, or
// while it runs the wait set and report it registered so far, and its resume.
func TurnRecord(res *result.Result, store jobs.Store, job jobs.Job) error {
	end, err := store.DeriveTurnEnd(job)
	if err != nil {
		return err
	}
	res.TurnEnd = end
	if end == nil {
		if res.WaitSet, err = store.ReadWaitSet(job.ID); err != nil {
			return err
		}
		if res.Report, err = store.ReadReport(job.ID); err != nil {
			return err
		}
	}
	res.ResumeOf = job.ResumeOf
	if end != nil && end.Kind == jobs.TurnSuspended {
		cont, err := store.FindContinuation(job, sessionRefs)
		if err != nil {
			return err
		}
		res.Resume, res.ContinuedBy = cont.Claim, cont.ContinuedBy
		resumed, err := startedContinuation(cont)
		if err != nil {
			return err
		}
		if resumed == "" {
			followers := jobs.FollowersIn(filepath.Dir(job.LogPath))
			res.Followers, res.WaitsOn = &followers, waitsOn(end)
		}
	} else if res.Resume, err = store.ReadResumeClaim(job.ID); err != nil {
		return err
	}
	return nil
}

func waitsOn(end *jobs.TurnEnd) []jobs.WaitMember {
	if end.WaitSet == nil {
		return nil
	}
	return end.WaitSet.Members
}

// JobRecord is one job's whole record by id: its result (the final message
// once it ended) with what its turn registered.
func (s *Service) JobRecord(ctx context.Context, raw JobRequest) (result.Result, error) {
	return s.jobRecordWithResolver(ctx, raw, nil)
}

func (s *Service) jobRecordWithResolver(ctx context.Context, raw JobRequest, resolver *jobs.StoreResolver) (result.Result, error) {
	res, job, jobStore, hasJob, err := s.jobResultWithJob(ctx, raw, true, true, resolver)
	if err != nil || res.Status == result.StatusNotFound || !hasJob {
		return res, err
	}
	return res, TurnRecord(&res, jobStore, job)
}

// SessionJobs lists a session's jobs, oldest first, from the session index:
// every job of the session wherever it ran, read without walking the user's
// whole job index once the session is indexed.
func (s *Service) SessionJobs(ctx context.Context, session string) ([]result.JobStatus, error) {
	refs, err := sessionRefs(session)
	if err != nil {
		return nil, err
	}
	requests := make([]JobRequest, 0, len(refs))
	for _, ref := range refs {
		requests = append(requests, JobRequest{CWD: ref.CWD, JobID: ref.ID})
	}
	records, err := s.jobStatuses(ctx, requests, statusListing, nil)
	if err != nil {
		return nil, err
	}
	sort.SliceStable(records, func(i, j int) bool {
		if records[i].StartedAt.Equal(records[j].StartedAt) {
			return records[i].JobID < records[j].JobID
		}
		return records[i].StartedAt.Before(records[j].StartedAt)
	})
	return records, nil
}

// sessionRefs is the session index, completed once for a session that began
// before it existed: from the full job index and the folders it names, read
// as a resume read them before, then marked complete.
func sessionRefs(session string) ([]jobs.JobRef, error) {
	refs, complete, err := jobs.SessionIndex(session)
	if err != nil || complete {
		return refs, err
	}
	known, err := jobs.IndexedJobs()
	if err != nil {
		return nil, err
	}
	imported, err := importArchivedJobMetadata(known)
	if err != nil {
		return nil, err
	}
	found, err := jobs.ScanSessionJobs(session, append(known, imported...))
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	for _, ref := range refs {
		seen[ref.ID] = true
	}
	for _, job := range found {
		if seen[job.ID] {
			continue
		}
		seen[job.ID] = true
		refs = append(refs, jobs.JobRef{ID: job.ID, CWD: job.CWD})
		if err := jobs.IndexSessionJob(session, job.ID, job.CWD); err != nil {
			return nil, err
		}
	}
	if err := jobs.MarkSessionIndexed(session); err != nil {
		return nil, err
	}
	sort.Slice(refs, func(i, j int) bool { return refs[i].ID < refs[j].ID })
	return refs, nil
}

// OpenContinuations are the suspended turns no follower has resumed yet.
func (s *Service) OpenContinuations(ctx context.Context) ([]result.Result, error) {
	refs, err := jobs.OpenContinuations()
	if err != nil {
		return nil, err
	}
	if len(refs) == 0 {
		return nil, nil
	}
	resolver := jobs.NewStoreResolver()
	type item struct {
		res result.Result
		err error
	}
	items := make([]item, len(refs))
	if len(refs) == 1 {
		res, err := s.jobRecordWithResolver(ctx, JobRequest{CWD: refs[0].CWD, JobID: refs[0].ID}, resolver)
		items[0] = item{res: res, err: err}
	} else {
		workers := listWorkerCount(len(refs))
		var next atomic.Int64
		var stopEarly atomic.Bool
		var wg sync.WaitGroup
		for w := 0; w < workers; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					if stopEarly.Load() {
						return
					}
					idx := int(next.Add(1) - 1)
					if idx >= len(refs) {
						return
					}
					res, err := s.jobRecordWithResolver(ctx, JobRequest{CWD: refs[idx].CWD, JobID: refs[idx].ID}, resolver)
					items[idx] = item{res: res, err: err}
					if err != nil {
						stopEarly.Store(true)
					}
				}
			}()
		}
		wg.Wait()
	}
	var out []result.Result
	for i, ref := range refs {
		if items[i].err != nil {
			return nil, items[i].err
		}
		res := items[i].res
		if res.TurnEnd == nil || res.TurnEnd.Kind != jobs.TurnSuspended || res.ContinuedBy != nil {
			// Resumed, continued by a later job of its session, or gone since it was listed: drop it from the list.
			_ = jobs.CloseContinuation(ref.ID)
			continue
		}
		if claim := res.Resume; claim != nil && claim.Failed == "" {
			// A launch in progress may still fail. Leave its index entry for
			// the launcher to close once the worker has started.
			if claim.Claimer != nil && !claim.Claimer.Gone() {
				continue
			}
			_, started, err := claimedJob(*claim)
			if err != nil {
				return nil, err
			}
			if started {
				_ = jobs.CloseContinuation(ref.ID)
				continue
			}
		}
		out = append(out, res)
	}
	return out, nil
}

// WaitRequest follows a job to its hand-off. FreshIn continues a turn whose
// folder was removed as a fresh conversation in that folder. ServiceUnit marks
// the per-job user service itself, which actively resumes turns while user
// `peeragent wait` calls only listen beside it.
type WaitRequest struct {
	JobID         string
	CWD           string
	FreshIn       string
	ServiceUnit   string
	Say           func(string)
	ShouldUpgrade func() bool
	// Park hands a wait that has lasted FollowParkAfter to the shared follower,
	// naming the turn it stands at. Follow then returns ErrFollowerParked.
	Park func(turnID, cwd string) error
}

// Follow waits for a job's turn to end and resumes each suspended turn once,
// when its wait set ends, until a turn ends otherwise: that turn's result is
// the hand-off. It returns the result with the wait's exit code.
//
// A lock another live process holds past the bounded wait ends nothing: the
// follower tries again, with a growing pause, from the turn it had reached. It
// is what wakes the job, and a loaded machine stalls a holder for longer.
func (s *Service) Follow(ctx context.Context, req WaitRequest) (result.Result, int, error) {
	pause, reached := followRetryPause, req.JobID
	for {
		res, code, err := s.follow(ctx, &req)
		if !errors.Is(err, jobs.ErrLockBusy) || ctx.Err() != nil {
			if err != nil && ctx.Err() == nil && !errors.Is(err, ErrFollowerUpgrade) && !errors.Is(err, ErrFollowerParked) {
				s.tellGivenUp(ctx, req, err)
			}
			return res, code, err
		}
		if req.JobID != reached {
			pause, reached = followRetryPause, req.JobID
		}
		if req.Say != nil {
			req.Say(fmt.Sprintf("peeragent wait: %v; still following job %s, trying again in %s", err, req.JobID, pause))
		}
		select {
		case <-ctx.Done():
			return res, code, ctx.Err()
		case <-time.After(pause):
		}
		pause = min(2*pause, time.Minute)
	}
}

// tellGivenUp tells the launcher, once a turn, that a parked turn is followed no
// longer and why: its session cannot be resumed, so nobody else would hear it.
func (s *Service) tellGivenUp(ctx context.Context, req WaitRequest, cause error) {
	store := jobs.NewStore(req.CWD)
	job, err := store.Load(req.JobID)
	if err != nil {
		return
	}
	end, err := store.DeriveTurnEnd(job)
	if err != nil || end == nil || end.Kind != jobs.TurnSuspended {
		return
	}
	if cont, err := store.FindContinuation(job, sessionRefs); err != nil || cont.Claim != nil || cont.ContinuedBy != nil {
		return
	}
	if s.activeFollowerService(ctx, job, req.ServiceUnit) != "" {
		return // This caller only listened.
	}
	note, err := os.OpenFile(filepath.Join(filepath.Dir(job.LogPath), "given-up-told"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	_ = note.Close()
	text := fmt.Sprintf("peeragent says this, not the agent: its turn is parked and nothing follows it any more, so it will not wake by itself: %v. "+
		"Resume it with peeragent --resume %s, or end it with peeragent --cancel %s.", cause, job.ID, job.ID)
	if _, err := s.Say(ctx, JobRequest{CWD: job.CWD, JobID: job.ID}, text); err != nil && req.Say != nil {
		req.Say(fmt.Sprintf("peeragent wait: the launcher of job %s could not be told that it is followed no longer: %v", job.ID, err))
	}
}

// follow is Follow up to the first busy lock; req names the turn it reached.
func (s *Service) follow(ctx context.Context, req *WaitRequest) (result.Result, int, error) {
	say := req.Say
	if say == nil {
		say = func(string) {}
	}
	id, cwd := req.JobID, req.CWD
	for {
		if req.ShouldUpgrade != nil && req.ShouldUpgrade() {
			return result.Result{}, 0, ErrFollowerUpgrade
		}
		req.JobID, req.CWD = id, cwd
		waiting, stopParking := req.parkLater(ctx)
		res, err := s.awaitTerminal(waiting, JobRequest{CWD: cwd, JobID: id}, say, req.ShouldUpgrade)
		parks := errors.Is(context.Cause(waiting), errFollowerParks)
		stopParking()
		if errors.Is(err, ErrFollowerUpgrade) {
			return result.Result{}, 0, ErrFollowerUpgrade
		}
		if parks && err != nil && ctx.Err() == nil {
			if req.parked(id, cwd, say) {
				return result.Result{}, 0, ErrFollowerParked
			}
			continue
		}
		if err != nil {
			return res, WaitExitRefused, err
		}
		if res.Status == result.StatusNotFound {
			return res, WaitExitRefused, fmt.Errorf("no job %s", id)
		}
		cwd = res.Metadata.CWD
		store := jobs.NewStore(cwd)
		job, err := store.Load(id)
		if errors.Is(err, fs.ErrNotExist) {
			// Its record folder is gone with only the kept result: that result, with the end sealed in it, is the hand-off.
			if res.TurnEnd != nil && res.TurnEnd.Kind == jobs.TurnSuspended {
				say(fmt.Sprintf("peeragent wait: job %s parked, and its record folder was removed since, so its turn cannot be resumed here", id))
			}
			return res, endCode(res.TurnEnd, res), nil
		}
		if err != nil {
			return res, WaitExitRefused, fmt.Errorf("load job %s: %w", id, err)
		}
		if err := TurnRecord(&res, store, job); err != nil {
			return res, WaitExitRefused, err
		}
		end := res.TurnEnd
		if end == nil || end.Kind != jobs.TurnSuspended {
			if !unbegunResume(job, res) {
				return res, endCode(end, res), nil
			}
			cont, err := store.FindContinuation(job, sessionRefs)
			if err != nil {
				return res, WaitExitRefused, err
			}
			if cont.Claim != nil {
				next, err := s.followClaim(ctx, store, job, *cont.Claim, say)
				if err != nil {
					return res, WaitExitRefused, err
				}
				if next == "" {
					continue
				}
				id, cwd = next, cont.Claim.CWD
				continue
			}
			if cont.ContinuedBy != nil {
				say(fmt.Sprintf("peeragent wait: job %s failed before its turn began, and its session went on as job %s; following that job", id, cont.ContinuedBy.ID))
				id, cwd = cont.ContinuedBy.ID, cont.ContinuedBy.CWD
				continue
			}
			if req.FreshIn == "" && earlierTries(job) < len(resumeRetryPauses) {
				if unit := s.activeFollowerService(ctx, job, req.ServiceUnit); unit != "" {
					if err := s.listenForTurnMove(ctx, store, job, unit, say); err != nil {
						return res, WaitExitRefused, err
					}
					continue
				}
			}
			next, nextCWD, err := s.retryResume(ctx, store, job, res, say)
			if err != nil {
				return res, WaitExitRefused, err
			}
			if next == "" {
				return res, endCode(end, res), nil
			}
			id, cwd = next, nextCWD
			continue
		}
		if res.Resume == nil && res.ContinuedBy != nil {
			say(fmt.Sprintf("peeragent wait: job %s's session went on as job %s without its resume claim; following that job", id, res.ContinuedBy.ID))
			id, cwd = res.ContinuedBy.ID, res.ContinuedBy.CWD
			continue
		}
		if res.Resume != nil {
			next, err := s.followClaim(ctx, store, job, *res.Resume, say)
			if err != nil {
				return res, WaitExitRefused, err
			}
			if next == "" {
				continue // an abandoned claim was cleared: resume it here
			}
			say(fmt.Sprintf("peeragent wait: following existing resume %s of job %s", next, id))
			id, cwd = next, res.Resume.CWD
			continue
		}
		if req.FreshIn == "" {
			if unit := s.activeFollowerService(ctx, job, req.ServiceUnit); unit != "" {
				if err := s.listenForTurnMove(ctx, store, job, unit, say); err != nil {
					return res, WaitExitRefused, err
				}
				continue
			}
		}
		for _, live := range end.Unwatched {
			say(fmt.Sprintf("peeragent wait: job %s left %s job %s (%s) live outside its wait set: add it with `peeragent park --job %s %s`, or leave it", id, live.Kind, live.Job, live.State, id, live.Job))
		}
		session := job.Session()
		if session == "" {
			return res, WaitExitRefused, fmt.Errorf("job %s parked but recorded no agent session to resume", id)
		}
		workdir, fresh := job.CWD, false
		if _, err := os.Stat(job.CWD); err != nil {
			if req.FreshIn == "" {
				return res, WaitExitRefused, fmt.Errorf("job %s parked in %s, which no longer exists, so its session cannot resume there; continue it as a fresh conversation in a replacement folder with `peeragent wait %s --fresh-in DIR`", id, job.CWD, id)
			}
			workdir, fresh = req.FreshIn, true
		}
		say(fmt.Sprintf("peeragent wait: job %s suspended on %s (%s); waiting on them", id, describeMembers(*end.WaitSet), end.WaitSet.Mode))
		waiter := heavyWaiter{dir: workdir, run: runCommand, say: say, shouldUpgrade: req.ShouldUpgrade}
		followerSession := CurrentClaudeSessionName()
		if req.ServiceUnit != "" {
			followerSession = ""
		}
		leave, err := store.RecordFollowerWithUnit(id, followerSession, req.ServiceUnit)
		if err != nil {
			say("peeragent wait: could not note this follower, waiting all the same: " + err.Error())
		}
		parking, stopParking := req.parkLater(ctx)
		waiting, stop := waitUntilClaimed(parking, store, id, end.WaitSet)
		outcome := waiter.followParked(waiting, job, *end.WaitSet)
		moved, parks := movedMeanwhile(waiting), errors.Is(context.Cause(waiting), errFollowerParks)
		stop(nil)
		stopParking()
		if parks && ctx.Err() == nil {
			parked := req.parked(id, workdir, say)
			leave()
			if parked {
				return result.Result{}, 0, ErrFollowerParked
			}
			continue
		}
		leave()
		if ctx.Err() != nil {
			return res, WaitExitRefused, ctx.Err()
		}
		if outcome.Upgrade || (req.ShouldUpgrade != nil && req.ShouldUpgrade()) {
			return result.Result{}, 0, ErrFollowerUpgrade
		}
		if moved {
			continue // resumed or canceled elsewhere, or parked on more: read it again
		}
		next, err := s.resumeTurnWithOutcome(ctx, store, job, session, workdir, fresh, resumePrompt(job, end, outcome, fresh), outcome)
		if errors.Is(err, jobs.ErrClaimed) || errors.Is(err, errWaitSetChanged) || errors.Is(err, errWaitResultChanged) {
			continue // another follower resumed it, the wait set changed, or a wait's revision/result changed before claim
		}
		if err != nil {
			return res, WaitExitRefused, err
		}
		say(fmt.Sprintf("peeragent wait: resumed job %s as job %s", id, next))
		id, cwd = next, workdir
	}
}

// parkLater ends the returned context once a wait has lasted FollowParkAfter,
// where this follower can hand it over.
func (r *WaitRequest) parkLater(ctx context.Context) (context.Context, func()) {
	if r.Park == nil {
		return ctx, func() {}
	}
	waiting, end := context.WithTimeoutCause(ctx, FollowParkAfter, errFollowerParks)
	return waiting, end
}

func (r *WaitRequest) parked(id, cwd string, say func(string)) bool {
	err := r.Park(id, cwd)
	if err != nil {
		say(fmt.Sprintf("peeragent follower: job %s waits in its own service: %v", id, err))
	}
	return err == nil
}

// activeFollowerService returns the active per-job follower user service unit
// for job when this caller is a listener (not the service itself).
func (s *Service) activeFollowerService(ctx context.Context, job jobs.Job, selfUnit string) string {
	if selfUnit != "" || s.follower == nil {
		return ""
	}
	unit := job.FollowerUnit
	if unit == "" && job.Spec.Returns != "" {
		originID := job.ID
		if job.Origin != nil && job.Origin.ID != "" {
			originID = job.Origin.ID
		}
		unit = FollowerUnitName(originID)
	}
	if unit == "" || !s.follower.Active(ctx, unit) {
		return ""
	}
	return unit
}

// listenForTurnMove passively watches a suspended or retryable turn while its
// per-job follower service owns resuming it: it never starts heavy wait, reads
// wait folders to claim, records itself as a follower, or claims a resume.
func (s *Service) listenForTurnMove(ctx context.Context, store jobs.Store, job jobs.Job, unit string, say func(string)) error {
	say(fmt.Sprintf("peeragent wait: job %s is followed by %s; listening", job.ID, unit))
	moved := func() (bool, error) {
		current, err := store.Load(job.ID)
		if errors.Is(err, fs.ErrNotExist) {
			return true, nil
		}
		if err != nil {
			return false, err
		}
		res, err := s.JobResult(ctx, JobRequest{CWD: current.CWD, JobID: current.ID})
		if err != nil {
			return false, err
		}
		if err := TurnRecord(&res, store, current); err != nil {
			return false, err
		}
		if res.ContinuedBy != nil {
			return true, nil
		}
		if res.Resume != nil {
			if res.Resume.Failed != "" {
				return true, nil
			}
			if _, started, err := claimedJob(*res.Resume); err != nil || started {
				return true, err
			}
		}
		end := res.TurnEnd
		if end == nil || end.Kind != jobs.TurnSuspended {
			if !unbegunResume(current, res) || earlierTries(current) >= len(resumeRetryPauses) {
				return true, nil
			}
			cont, err := store.FindContinuation(current, sessionRefs)
			if err != nil {
				return false, err
			}
			if cont.ContinuedBy != nil {
				return true, nil
			}
			if cont.Claim != nil {
				if cont.Claim.Failed != "" {
					return true, nil
				}
				if _, started, err := claimedJob(*cont.Claim); err != nil || started {
					return true, err
				}
			}
		}
		return false, nil
	}
	ticker := time.NewTicker(followInterval)
	defer ticker.Stop()
	for {
		done, err := moved()
		if err != nil || done {
			return err
		}
		if !s.follower.Active(ctx, unit) {
			// Recheck once after the service stops: it may have written the
			// resume claim or observed a cancellation right before exiting.
			_, err := moved()
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func (s *Service) awaitTerminal(ctx context.Context, req JobRequest, say func(string), shouldUpgrade func() bool) (result.Result, error) {
	ticker := time.NewTicker(followInterval)
	defer ticker.Stop()
	looked := time.Now()
	lastUpgrade := time.Now()
	for {
		if shouldUpgrade != nil && time.Since(lastUpgrade) >= upgradeCheckInterval {
			lastUpgrade = time.Now()
			if shouldUpgrade() {
				return result.Result{}, ErrFollowerUpgrade
			}
		}
		res, err := s.PollJobResult(ctx, req)
		if err != nil || res.Status != result.StatusRunning {
			if err == nil {
				full, fullErr := s.JobResult(ctx, req)
				if fullErr == nil {
					res = full
				}
			}
			return res, err
		}
		if time.Since(looked) >= silentLook {
			looked = time.Now()
			if told, err := s.tellSilence(ctx, JobRequest{CWD: res.Metadata.CWD, JobID: req.JobID}); err != nil {
				say(fmt.Sprintf("peeragent wait: job %s is silent and its launcher could not be told: %v", req.JobID, err))
			} else if told != "" {
				say("peeragent wait: " + told)
			}
		}
		select {
		case <-ctx.Done():
			return res, ctx.Err()
		case <-ticker.C:
		}
	}
}

func endCode(end *jobs.TurnEnd, res result.Result) int {
	if end != nil && end.Kind == jobs.TurnFinished {
		return WaitExitFinished
	}
	if end == nil {
		return stoppedCode(res)
	}
	return WaitExitStopped
}

func stoppedCode(res result.Result) int {
	if res.Status == result.StatusSuccess {
		return WaitExitFinished
	}
	return WaitExitStopped
}

func describeMembers(set jobs.WaitSet) string {
	parts := make([]string, 0, len(set.Members))
	for _, member := range set.Members {
		part := member.Kind + " " + member.Handle
		if !member.Required {
			part += " (optional)"
		}
		parts = append(parts, part)
	}
	return strings.Join(parts, ", ")
}

// resumePrompt is what a resumed turn reads first: each runner's answer, then
// its messages. A fresh continuation also gets the work it continues. When an
// early failure wakes a turn while other handles are still open, it names what
// failed, what is still open, and the one command to park on the open handles.
func resumePrompt(job jobs.Job, end *jobs.TurnEnd, outcome waitOutcome, fresh bool) string {
	var b strings.Builder
	if fresh {
		origin := jobs.JobRef{ID: job.ID, CWD: job.CWD}
		if job.Origin != nil {
			origin = *job.Origin
		}
		fmt.Fprintf(&b, "You continue the work of job %s, whose folder %s was removed while it waited. The task it began with follows; then what its turn waited on reached.\n\n", job.ID, job.CWD)
		if prompt, err := jobs.NewStore(origin.CWD).ReadPrompt(origin.ID); err == nil {
			fmt.Fprintf(&b, "The task (job %s):\n\n%s\n\n", origin.ID, strings.TrimSpace(prompt))
		}
		if job.StartRevision != "" {
			fmt.Fprintf(&b, "Its work began at commit %s on branch %s: look there and on that branch for what it already did.\n\n", job.StartRevision, job.Branch)
		}
	}
	if outcome.Outpaced {
		fmt.Fprintf(&b, "Woken early because newer jobs passed a waiting job. The open jobs continue.\n\n%s\n\nTo wait again run %s\n", strings.Join(outcome.Lines, "\n\n"), reparkCommand(outcome.Open, outcome.OpenOptional))
	} else if outcome.Failed && len(outcome.Open) > 0 {
		fmt.Fprintf(&b, "Woken early because %s failed while other waited handles are still open (they are still running and were not cancelled):\n\n%s\n\n",
			strings.Join(outcome.FailedHandles, ", "), strings.Join(outcome.Lines, "\n\n"))
		openTokens := make([]string, 0, len(outcome.Open))
		for _, m := range outcome.Open {
			openTokens = append(openTokens, memberHandleToken(m))
		}
		fmt.Fprintf(&b, "Still open: %s\nTo park on the remaining open handle(s) again: %s\n\n",
			strings.Join(openTokens, ", "), reparkCommand(outcome.Open, outcome.OpenOptional))
	} else {
		fmt.Fprintf(&b, "What you parked on (%s) reached these ends:\n\n%s\n\n", end.WaitSet.Mode, strings.Join(outcome.Lines, "\n\n"))
	}
	b.WriteString("Read your messages first (peeragent inbox): any that arrived while you were suspended come before this. Where two messages disagree, the later one holds. Then carry on from where you parked.\n")
	return b.String()
}

// resumeTurn claims the suspended turn's one resume, recording the resume's
// job id with the claim before that job exists, then launches it. A claim
// another follower holds returns jobs.ErrClaimed.
func (s *Service) resumeTurn(ctx context.Context, store jobs.Store, job jobs.Job, session, workdir string, fresh bool, prompt string) (string, error) {
	return s.resumeTurnWithOutcome(ctx, store, job, session, workdir, fresh, prompt, waitOutcome{})
}

func (s *Service) resumeTurnWithOutcome(ctx context.Context, store jobs.Store, job jobs.Job, session, workdir string, fresh bool, prompt string, outcome waitOutcome) (string, error) {
	next, err := jobs.NewJobID()
	if err != nil {
		return "", err
	}
	self := jobs.IdentifyProcess(os.Getpid())
	claim := jobs.ResumeClaim{Session: session, Turn: job.ID, Job: next, CWD: workdir, Fresh: fresh, Claimer: &self, ClaimedAt: time.Now().UTC()}
	if err := store.WithJobLock(job.ID, func() error {
		// Recheck under the turn's lock: either a resume claim (from another
		// follower or a manual resume) or a pre-claim later job means this
		// turn already went on.
		cont, err := store.FindContinuation(job, sessionRefs)
		if err != nil {
			return err
		}
		if cont.Claim != nil || cont.ContinuedBy != nil {
			return jobs.ErrClaimed
		}
		current, err := store.Load(job.ID)
		if err != nil {
			return err
		}
		if current.Status == jobs.StatusCancelled || !sameWait(sealedWait(job), sealedWait(current)) {
			return errWaitSetChanged
		}
		return claimWithWaitResults(ctx, job.CWD, sealedWait(current), outcome, func() error {
			return store.ClaimResume(job.ID, claim)
		})
	}); err != nil {
		return "", err
	}
	if err := s.launchResume(ctx, job, claim, prompt); err != nil {
		settleErr := store.WithJobLockBlocking(job.ID, func() error {
			return releaseResumeClaim(store, claim, err)
		})
		return "", fmt.Errorf("resume job %s: %w", job.ID, errors.Join(err, settleErr))
	}
	_ = jobs.CloseContinuation(job.ID)
	return next, nil
}

var errResumeMismatch = errors.New("resume job ID mismatch")

// Only a definite refusal closes the claim to retries. A stopped follower
// relinquishes its identity even when the process itself is still alive.
func releaseResumeClaim(store jobs.Store, claim jobs.ResumeClaim, cause error) error {
	claim.Claimer = nil
	if errors.Is(cause, fs.ErrPermission) || errors.Is(cause, fs.ErrInvalid) ||
		errors.Is(cause, syscall.ENOEXEC) || errors.Is(cause, errResumeMismatch) {
		claim.Failed = cause.Error()
	} else if _, err := jobs.NewStore(claim.CWD).Load(claim.Job); errors.Is(err, fs.ErrNotExist) {
		return store.ClearResumeClaim(claim.Turn, claim.Job)
	} else if err != nil {
		return fmt.Errorf("load claimed resume %s: %w", claim.Job, err)
	}
	return store.ReplaceResumeClaim(claim.Turn, claim)
}

// resumeDelegation is what a resume launches: the parked turn's own choices, with the account its caller named.
func resumeDelegation(job jobs.Job, claim jobs.ResumeClaim, prompt string) input.Delegation {
	delegation := input.Delegation{
		TaskText:        prompt,
		CWD:             claim.CWD,
		Agent:           job.Spec.Agent,
		FullAccess:      !job.Spec.SandboxRequested,
		Profile:         job.Spec.Profile,
		Model:           job.Spec.Model,
		Effort:          job.Spec.Effort,
		KeepTerminalEnv: job.Spec.KeepTerminalEnv,
		RetryCapacity:   job.Spec.RetryCapacity,
		CapacityBackoff: job.Spec.CapacityBackoff,
		Returns:         job.Spec.Returns,
		Account:         job.Spec.Account, // Without one the session's account is preferred, as ever.
		JobID:           claim.Job,
		ResumeOf:        &jobs.JobRef{ID: job.ID, CWD: job.CWD},
		FollowerUnit:    job.FollowerUnit,
	}
	if delegation.Agent == string(agent.CodexID) && delegation.RetryCapacity == 0 {
		delegation.RetryCapacity = defaultResumeRetryCapacity
	}
	if delegation.CapacityBackoff == 0 {
		delegation.CapacityBackoff = 10 * time.Minute
	}
	return delegation
}

func (s *Service) launchResume(ctx context.Context, job jobs.Job, claim jobs.ResumeClaim, prompt string) error {
	delegation := resumeDelegation(job, claim, prompt)
	if claim.Fresh {
		// A new conversation in the replacement folder: the session's unread
		// mail goes with it as its pending messages.
		previous, err := previousSessionJobs(job.Spec.Agent, claim.Session, job.CWD)
		if err != nil {
			return err
		}
		for _, prior := range previous {
			if !prior.IndexedOnly {
				delegation.InboxFrom = append(delegation.InboxFrom, jobs.InboxSource{JobID: prior.ID, CWD: prior.CWD})
			}
		}
		origin := jobs.JobRef{ID: job.ID, CWD: job.CWD}
		if job.Origin != nil {
			origin = *job.Origin
		}
		delegation.Origin = &origin
	} else {
		delegation.Resume = claim.Session
	}
	// A busy session lock can prevent creation. Once a job exists, its
	// launcher and worker own retries under that same ID.
	var res result.Result
	err := retryResumeStart(ctx, func() (bool, error) {
		var launchErr error
		res, launchErr = s.Launch(ctx, delegation)
		return res.Metadata.JobID != "", launchErr
	})
	if err != nil {
		return err
	}
	if res.Metadata.JobID != claim.Job {
		return fmt.Errorf("%w: launched job %s, not the claimed job %s", errResumeMismatch, res.Metadata.JobID, claim.Job)
	}
	return nil
}

// A claim alone can still be cleared. A wait owner must keep checking the
// result until the new worker starts or the turn ends.
func startedContinuation(cont jobs.Continuation) (string, error) {
	if cont.Claim != nil {
		if cont.Claim.Failed != "" {
			return "", nil
		}
		if _, started, err := claimedJob(*cont.Claim); err != nil || !started {
			return "", err
		}
	}
	return cont.JobID(), nil
}

// claimedJob distinguishes a missing job from a created job still waiting
// for a worker. Either a worker registration or a terminal result settles it.
func claimedJob(claim jobs.ResumeClaim) (*jobs.Job, bool, error) {
	store := jobs.NewStore(claim.CWD)
	job, err := store.Load(claim.Job)
	if errors.Is(err, fs.ErrNotExist) {
		// A removed checkout can leave the entire hand-off in the archive.
		_, found, err := readArchivedJobResult(JobRequest{JobID: claim.Job, CWD: claim.CWD})
		return nil, found, err
	}
	if err != nil {
		return nil, false, fmt.Errorf("load claimed resume %s: %w", claim.Job, err)
	}
	if job.Worker != nil || jobs.IsTerminalStatus(job.Status) {
		return &job, true, nil
	}
	_, err = store.ReadPID(job.ID)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, false, fmt.Errorf("read worker PID for %s: %w", job.ID, err)
	}
	return &job, err == nil, nil
}

// followClaim follows a resume another follower claimed. A claim whose
// claimer is gone is reconciled by its recorded process identity: a job it
// created but never started is started here; one it never created leaves the
// claim cleared, and next is empty so the caller resumes the turn itself.
func (s *Service) followClaim(ctx context.Context, store jobs.Store, job jobs.Job, claim jobs.ResumeClaim, say func(string)) (string, error) {
	if claim.Failed != "" {
		return "", fmt.Errorf("job %s's resume (job %s) could not start: %s", job.ID, claim.Job, claim.Failed)
	}
	told := false
	for {
		next, started, err := claimedJob(claim)
		if err != nil {
			return "", err
		}
		if started {
			_ = jobs.CloseContinuation(job.ID)
			return claim.Job, nil
		}
		claimerLive := claim.Claimer != nil && !claim.Claimer.Gone()
		if claimerLive {
			if !told {
				told = true
				say(fmt.Sprintf("peeragent wait: process %d is resuming job %s as job %s; waiting for it", claim.Claimer.PID, job.ID, claim.Job))
			}
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-time.After(claimerPollEvery):
			}
			current, err := store.ReadResumeClaim(job.ID)
			if err != nil || current == nil || current.Job != claim.Job || current.Claimer == nil || current.Failed != "" {
				return "", err // Follow rereads the released or replaced claim.
			}
			continue
		}
		if next == nil {
			say(fmt.Sprintf("peeragent wait: job %s's resume claim names job %s, which its claimer never created; claiming it again", job.ID, claim.Job))
			return "", store.WithJobLock(job.ID, func() error {
				// The original launcher could have created the child between
				// our first read and the observation that it died.
				if current, started, err := claimedJob(claim); err != nil || current != nil || started {
					return err
				}
				return store.ClearResumeClaim(job.ID, claim.Job)
			})
		}
		say(fmt.Sprintf("peeragent wait: job %s's resume job %s was created but never started; starting it", job.ID, claim.Job))
		executable, err := s.executable()
		if err != nil {
			return "", err
		}
		// The suspended turn's lock makes one follower the starter: a second
		// one finds the pid the first start wrote.
		err = store.WithJobLock(job.ID, func() error {
			current, started, err := claimedJob(claim)
			if err != nil || started {
				return err
			}
			if current == nil {
				return fmt.Errorf("claimed job %s disappeared: %w", claim.Job, fs.ErrNotExist)
			}
			return s.launcher.Launch(executable, *current)
		})
		if err != nil {
			return "", fmt.Errorf("start claimed resume job %s: %w", next.ID, err)
		}
		_ = jobs.CloseContinuation(job.ID)
		return claim.Job, nil
	}
}
