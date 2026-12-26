package jobs

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"
)

// Follower is a `peeragent wait` or per-job user service that will resume a
// parked turn. Each writes one small file in the turn's folder while it waits;
// followers of releases before v0.42.11 write none.
type Follower struct {
	ProcessIdentity
	// Session is the Claude Code session the follower runs in, if any.
	Session string `json:"session"`
	// Unit is the systemd user service following the job, if any.
	Unit  string    `json:"unit,omitempty"`
	Since time.Time `json:"since"`
}

const followersDir = "followers"

// RecordFollower notes this process as a follower of the turn until leave.
func (s Store) RecordFollower(id, session string) (leave func(), err error) {
	return s.RecordFollowerWithUnit(id, session, "")
}

// RecordFollowerWithUnit notes this process and its optional systemd unit as a
// follower of the turn until leave.
func (s Store) RecordFollowerWithUnit(id, session, unit string) (leave func(), err error) {
	dir, err := s.jobDir(id)
	if err != nil {
		return func() {}, err
	}
	dir = filepath.Join(dir, followersDir)
	if err := os.Mkdir(dir, 0o700); err != nil && !os.IsExist(err) {
		return func() {}, err
	}
	f := Follower{ProcessIdentity: SelfIdentity(), Session: session, Unit: unit, Since: time.Now().UTC()}
	data, err := json.Marshal(f)
	if err != nil {
		return func() {}, err
	}
	path := filepath.Join(dir, fmt.Sprintf("%d-%d.json", f.PID, f.Since.UnixNano()))
	return func() { _ = os.Remove(path) }, AtomicWriteFile(path, data, 0o600)
}

// FollowersIn lists the living followers noted in a turn's folder, the
// longest-waiting first; never nil.
func FollowersIn(dir string) []Follower {
	out := []Follower{}
	paths, _ := filepath.Glob(filepath.Join(dir, followersDir, "*.json"))
	for _, path := range paths {
		var f Follower
		data, err := os.ReadFile(path)
		if err != nil || json.Unmarshal(data, &f) != nil || f.PID == 0 || f.Gone() {
			continue
		}
		out = append(out, f)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Since.Before(out[j].Since) })
	return out
}
