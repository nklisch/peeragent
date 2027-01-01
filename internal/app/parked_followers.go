package app

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/nklisch/peeragent/internal/jobs"
)

// SharedFollowerUnit is the user service that waits for every parked follower.
//
// A job's own follower service spends nearly all its life waiting. Once it has
// waited FollowParkAfter in one place, it writes down where it stands, hands
// that to the shared service and exits. The shared service only waits: it reads
// the turn or its wait set, and starts the job's own service again, with the
// environment it was launched with, as soon as there is anything to do. That
// service takes the note back and goes on as if it had never left. A note
// outlives both processes, so a restart of either loses nobody.
const SharedFollowerUnit = "peeragent-followers.service"

// sharedFollowerUnitName keeps a state directory of its own, a test's, apart
// from the real followers.
func sharedFollowerUnitName() string {
	dir := os.Getenv("PEERAGENT_STATE_DIR")
	if dir == "" {
		return SharedFollowerUnit
	}
	return fmt.Sprintf("peeragent-followers-%x.service", sha256.Sum256([]byte(dir)))[:36] + ".service"
}

// ErrFollowerParked is returned by Follow once the shared follower has taken
// over the wait.
var ErrFollowerParked = errors.New("the shared follower waits from here")

var errFollowerParks = errors.New("handing the wait to the shared follower")

// FollowParkAfter is how long a follower waits in one place before it hands
// the wait over: longer than heavy takes to say what has ended already.
var FollowParkAfter = 45 * time.Second

const parkedLook = 250 * time.Millisecond

// ParkedFollower is what a job's follower service needs to go on.
type ParkedFollower struct {
	JobID      string    `json:"job_id"` // the launch the service is named for
	TurnID     string    `json:"turn_id"`
	TurnCWD    string    `json:"turn_cwd"`
	CWD        string    `json:"cwd"`
	Executable string    `json:"executable"`
	LogPath    string    `json:"log_path"`
	Env        []string  `json:"env"`
	Since      time.Time `json:"since"`
}

// FollowerParking is a FollowerManager whose followers can share one waiter.
type FollowerParking interface {
	// Environment is what a follower service of this process passes on.
	Environment() []string
	// EnsureShared starts the shared follower where none runs.
	EnsureShared(executable string) error
	// StartParked starts the job's own service from its note.
	StartParked(ParkedFollower) error
}

func parkedDir() (string, error) {
	root, err := jobs.StateRoot()
	if err != nil {
		return "", err
	}
	return filepath.Join(root, "followers"), nil
}

func parkedPath(jobID string) (string, error) {
	if err := jobs.ValidateID(jobID); err != nil {
		return "", err
	}
	dir, err := parkedDir()
	return filepath.Join(dir, jobID+".json"), err
}

// TakeParkedFollower removes the job's note: its own service follows it again.
func TakeParkedFollower(jobID string) error {
	path, err := parkedPath(jobID)
	if err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// ParkFollower leaves a note for the job launched as jobID in cwd, whose chain
// stands at turnID, and makes sure that the shared follower runs. On an error
// no note stands and the caller goes on waiting itself.
func (s *Service) ParkFollower(jobID, cwd, turnID, turnCWD string) error {
	parking, ok := s.follower.(FollowerParking)
	if !ok {
		return errors.New("this machine has no shared follower")
	}
	executable, err := s.executable()
	if err != nil {
		return err
	}
	p := ParkedFollower{JobID: jobID, TurnID: turnID, TurnCWD: turnCWD, CWD: cwd, LogPath: os.DevNull, Env: parking.Environment(),
		Executable: FollowerExecutable(os.Args[0], executable), Since: time.Now().UTC()}
	if job, err := jobs.NewStore(cwd).Load(jobID); err == nil {
		p.LogPath = followerLog(job)
	}
	path, err := parkedPath(p.JobID)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	data, err := json.Marshal(p)
	if err != nil {
		return err
	}
	if err := jobs.AtomicWriteFile(path, data, 0o600); err != nil {
		return err
	}
	if sharedFollowerLives() {
		return nil
	}
	if err := parking.EnsureShared(p.Executable); err != nil {
		_ = os.Remove(path)
		return err
	}
	return nil
}

// parkedFollower reports whether the unit's job has left its note.
func parkedFollower(unit string) bool {
	path, err := parkedPath(strings.TrimSuffix(strings.TrimPrefix(unit, "peeragent-follow-"), ".service"))
	if err != nil {
		return false
	}
	_, err = os.Stat(path)
	return err == nil
}

func readParkedFollowers() ([]ParkedFollower, error) {
	dir, err := parkedDir()
	if err != nil {
		return nil, err
	}
	paths, err := filepath.Glob(filepath.Join(dir, "*.json"))
	if err != nil {
		return nil, err
	}
	sort.Strings(paths)
	var out []ParkedFollower
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			continue // taken since
		}
		var p ParkedFollower
		if err := json.Unmarshal(data, &p); err != nil || p.JobID+".json" != filepath.Base(path) {
			continue
		}
		out = append(out, p)
	}
	return out, nil
}

func sharedIdentityPath() (string, error) {
	dir, err := parkedDir()
	return filepath.Join(dir, "shared.pid"), err
}

// sharedFollowerLives reads the shared follower's own mark, so that a listener
// that asks every two seconds starts no process.
func sharedFollowerLives() bool {
	path, err := sharedIdentityPath()
	if err != nil {
		return false
	}
	var who jobs.ProcessIdentity
	data, err := os.ReadFile(path)
	return err == nil && json.Unmarshal(data, &who) == nil && who.PID != 0 && !who.Gone()
}

// WaitForParked is the shared follower: it waits for every note in the folder
// until ctx ends or a newer release is installed.
func (s *Service) WaitForParked(ctx context.Context, say func(string), shouldUpgrade func() bool) error {
	parking, ok := s.follower.(FollowerParking)
	if !ok {
		return errors.New("this machine has no shared follower")
	}
	path, err := sharedIdentityPath()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	data, err := json.Marshal(jobs.SelfIdentity())
	if err != nil {
		return err
	}
	if err := jobs.AtomicWriteFile(path, data, 0o600); err != nil {
		return err
	}
	ctx, stop := context.WithCancel(ctx)
	hub := newHeavyHub(runCommand, say)
	left := make(chan struct{})
	go func() {
		defer close(left)
		hub.watch(ctx)
	}()
	defer func() { // A newer release takes this process over: no `heavy wait` of ours may outlive it.
		stop()
		<-left
	}()
	held := make(map[string]context.CancelFunc)
	done := make(chan string)
	lastUpgrade := time.Now()
	var folder time.Time
	for {
		if shouldUpgrade != nil && time.Since(lastUpgrade) >= upgradeCheckInterval {
			lastUpgrade = time.Now()
			if shouldUpgrade() {
				return ErrFollowerUpgrade
			}
		}
		if info, err := os.Stat(filepath.Dir(path)); err == nil && !info.ModTime().Equal(folder) {
			parked, err := readParkedFollowers()
			if err != nil {
				return err
			}
			// A note written in the clock tick of this look has the same time: only a folder at rest is not read again.
			if folder = info.ModTime(); time.Since(folder) < time.Second {
				folder = time.Time{}
			}
			there := make(map[string]bool, len(parked))
			for _, p := range parked {
				there[p.JobID] = true
				if held[p.JobID] != nil {
					continue
				}
				waiting, leave := context.WithCancel(ctx)
				held[p.JobID] = leave
				go func() {
					s.waitForParked(waiting, p, hub, parking, say)
					select {
					case done <- p.JobID:
					case <-ctx.Done():
					}
				}()
			}
			for id, leave := range held {
				if !there[id] {
					leave()
				}
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case id := <-done:
			held[id]()
			delete(held, id)
			folder = time.Time{}
		case <-time.After(parkedLook):
		}
	}
}

// waitForParked waits for one note and hands it to the job's own service. It
// returns once that service has taken the note, or the note is gone.
func (s *Service) waitForParked(ctx context.Context, p ParkedFollower, hub *heavyHub, parking FollowerParking, say func(string)) {
	tell := func(line string) { say("job " + p.JobID + ": " + line) }
	func() {
		// The others wait in this process too: a fault in one job's records wakes that job's own service, which meets it alone.
		defer func() {
			if fault := recover(); fault != nil {
				tell(fmt.Sprintf("the wait failed: %v", fault))
			}
		}()
		s.untilParkedCanGoOn(ctx, p, hub, tell)
	}()
	for pause := time.Second; ctx.Err() == nil; pause = min(2*pause, time.Minute) {
		if err := parking.StartParked(p); err != nil {
			tell("its service could not be started, trying again: " + err.Error())
		}
		// The loop above ends ctx when the note is gone.
		select {
		case <-ctx.Done():
		case <-time.After(pause + time.Second):
		}
	}
}

// untilParkedCanGoOn returns when the job's own service has something to do:
// its turn ended, its wait set settled, or anything this wait cannot judge.
func (s *Service) untilParkedCanGoOn(ctx context.Context, p ParkedFollower, hub *heavyHub, say func(string)) {
	res, err := s.awaitTerminal(ctx, JobRequest{CWD: p.TurnCWD, JobID: p.TurnID}, say, nil)
	if err != nil {
		return
	}
	store := jobs.NewStore(res.Metadata.CWD)
	job, err := store.Load(p.TurnID)
	if err != nil || TurnRecord(&res, store, job) != nil {
		return
	}
	end := res.TurnEnd
	if end == nil || end.Kind != jobs.TurnSuspended || res.Resume != nil || res.ContinuedBy != nil || job.Session() == "" {
		return
	}
	if _, err := os.Stat(job.CWD); err != nil {
		return
	}
	leave, err := store.RecordFollowerWithUnit(job.ID, "", sharedFollowerUnitName())
	if err != nil {
		say("could not note this follower, waiting all the same: " + err.Error())
	}
	defer leave()
	waiting, stop := waitUntilClaimed(ctx, store, job.ID, end.WaitSet)
	defer stop(nil)
	waiter := heavyWaiter{dir: job.CWD, run: runCommand, say: say, hub: hub}
	waiter.followParked(waiting, job, counted(*end.WaitSet))
}

// Heavy reports a passed job once. The shared service must leave that
// observation with this turn for its own follower to see after restart.
// A fresh slice still takes precedence if the job has since ended.
type queueWarning struct {
	Handle string
	Part   int
}

func (w *heavyWaiter) followParked(ctx context.Context, job jobs.Job, set jobs.WaitSet) waitOutcome {
	path := filepath.Join(filepath.Dir(job.LogPath), "queue-warning.json")
	if w.hub == nil {
		if data, err := os.ReadFile(path); err == nil {
			var warning queueWarning
			if json.Unmarshal(data, &warning) == nil && warning.Part > 0 {
				w.warning = &warning
			}
		}
	}
	outcome := w.waitMembersWithOutcome(ctx, set)
	if w.hub != nil && outcome.Outpaced {
		data, _ := json.Marshal(w.warning)
		if err := jobs.AtomicWriteFile(path, data, 0o600); err != nil {
			w.say("could not leave queue warning: " + err.Error())
		}
	}
	return outcome
}

// counted is the set without the optional members, whose answers only the
// resume prompt holds.
func counted(set jobs.WaitSet) jobs.WaitSet {
	if set.Mode == jobs.WaitFirst {
		return set
	}
	var members []jobs.WaitMember
	for _, m := range set.Members {
		if m.Required {
			members = append(members, m)
		}
	}
	if len(members) > 0 {
		set.Members = members
	}
	return set
}

func followerLog(job jobs.Job) string {
	return filepath.Join(filepath.Dir(job.LogPath), "follower.log")
}
