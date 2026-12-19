package jobs

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
)

// A listing observes job folders without taking any lock, acknowledging mail,
// clearing claims or repairing anything. Each folder is read between two
// readings of its revision and owner (revision.go): a writer in between makes
// the observation busy, retried once, never trusted.

// Observation is one job folder as a listing sees it.
type Observation struct {
	Dir      string
	Job      Job
	Result   []byte
	TurnEnd  *TurnEnd
	Claim    *ResumeClaim
	Messages *MessageStats
	Progress *Progress
	// Busy is a live or uncertain owner, or a writer that changed the
	// revision during both attempts: mutable facts are unresolved.
	Busy bool
	// StaleOwner is an owner file left by a provably dead holder: atomic
	// facts are read, the claim and mailbox stay unresolved, and only a
	// writer (peeragent catalog repair ID) removes it.
	StaleOwner bool
	// Partial names what could not be read; the row keeps what was.
	Partial []string
}

// ObserveOptions chooses the optional reads.
type ObserveOptions struct {
	Progress bool
	Mailbox  bool
	Turn     bool
}

// ObserveJob reads one job folder lock-free.
func ObserveJob(dir string, opts ObserveOptions) (Observation, error) {
	var obs Observation
	var err error
	for attempt := 0; attempt < 2; attempt++ {
		obs, err = observeOnce(dir, opts)
		if err != nil || !obs.Busy || obs.StaleOwner {
			return obs, err
		}
	}
	return obs, nil
}

func observeOnce(dir string, opts ObserveOptions) (Observation, error) {
	obs := Observation{Dir: dir}
	before, err := ReadJobRevision(dir)
	if err != nil {
		return obs, err
	}
	ownerLive := false
	if before.Owner != "" {
		if owner, ok := parseOwner(before.Owner); ok && owner.Gone() {
			obs.StaleOwner = true
		} else {
			ownerLive = true
		}
	}
	id := filepath.Base(dir)
	job, err := loadJobFile(dir)
	if err != nil {
		return obs, err
	}
	if job.ID != id {
		return obs, fmt.Errorf("job folder %s holds job %q", dir, job.ID)
	}
	obs.Job = job
	// result.json is one atomic fact: it can lead job.json.
	if data, err := ReadFile(filepath.Join(dir, "result.json")); err == nil {
		obs.Result = data
	} else if !errors.Is(err, fs.ErrNotExist) {
		obs.Partial = append(obs.Partial, "result: "+err.Error())
	}
	store := Store{Root: filepath.Dir(dir), local: true}
	if opts.Progress && job.LogPath != "" {
		if p, err := ReadProgress(job.LogPath); err == nil {
			obs.Progress = &p
		} else {
			obs.Partial = append(obs.Partial, "progress: "+err.Error())
		}
	}
	if ownerLive || obs.StaleOwner {
		// Multi-file facts cannot be assembled under a writer.
		obs.Busy = ownerLive
		return obs, nil
	}
	if opts.Turn {
		if end, err := store.DeriveTurnEnd(job); err == nil {
			obs.TurnEnd = end
		} else {
			obs.Partial = append(obs.Partial, "turn end: "+err.Error())
		}
		if claim, err := store.ReadResumeClaim(id); err == nil {
			obs.Claim = claim
		} else {
			obs.Partial = append(obs.Partial, "resume claim: "+err.Error())
		}
	}
	if opts.Mailbox {
		if m, err := store.ObserveMailbox(id); err == nil {
			stats := m.Stats()
			obs.Messages = &stats
		} else {
			obs.Partial = append(obs.Partial, "mailbox: "+err.Error())
		}
	}
	after, err := ReadJobRevision(dir)
	if err != nil {
		return obs, err
	}
	if after != before {
		obs.Busy = true
		obs.TurnEnd, obs.Claim, obs.Messages = nil, nil, nil
		return obs, nil
	}
	again, err := loadJobFile(dir)
	if err != nil || again.ID != job.ID || !again.UpdatedAt.Equal(job.UpdatedAt) {
		// An older writer, which writes no revision, replaced the record.
		obs.Busy = true
		obs.TurnEnd, obs.Claim, obs.Messages = nil, nil, nil
	}
	return obs, nil
}

func loadJobFile(dir string) (Job, error) {
	content, err := ReadFile(filepath.Join(dir, "job.json"))
	if err != nil {
		return Job{}, err
	}
	var job Job
	record := storedJob{jobRecord: (*jobRecord)(&job)}
	if err := json.Unmarshal(content, &record); err != nil {
		return Job{}, err
	}
	if record.MessagingEnabled != nil {
		job.messagingRecorded = true
		job.MessagingEnabled = *record.MessagingEnabled
	}
	return job, nil
}

func parseOwner(data string) (ProcessIdentity, bool) {
	if data == "\x00empty" {
		return ProcessIdentity{}, false
	}
	var owner ProcessIdentity
	if json.Unmarshal([]byte(data), &owner) != nil {
		owner.PID, _ = strconv.Atoi(strings.TrimSpace(data))
	}
	return owner, owner.PID > 1
}

// ObserveMailbox is ReadMailboxLocked resolved in memory: attempts a dead
// worker left are settled for the reading only, and nothing is written.
func (s Store) ObserveMailbox(id string) (Mailbox, error) {
	m, err := s.readMessageFilesLocked(id)
	if err != nil {
		return m, err
	}
	m.state, err = s.readInboxStateLocked(id)
	if err != nil {
		return m, err
	}
	if m.state.Read > len(m.Inbox) {
		return m, fmt.Errorf("inbox cursor outside mailbox of %d", len(m.Inbox))
	}
	for index, entry := range m.state.Entries {
		if index < m.state.Read || index >= len(m.Inbox) || (!entry.Read && entry.Attempt == nil) || (entry.Read && entry.Attempt != nil) {
			return m, fmt.Errorf("invalid inbox entry state at %d", index)
		}
	}
	if changed, err := resolveInboxState(&m.state); err != nil {
		return m, err
	} else if changed {
		m.state.advanceRead()
	}
	m.Read = m.state.Read
	for index := m.Read; index < len(m.Inbox); index++ {
		entry := m.state.Entries[index]
		if !entry.Read && entry.Attempt == nil {
			m.unread = append(m.unread, index)
		}
	}
	return m, nil
}

// WorkerObservation classifies a running candidate's recorded identity.
type WorkerObservation string

const (
	WorkerAlive      WorkerObservation = "alive"
	WorkerLost       WorkerObservation = "lost"
	WorkerUnknown    WorkerObservation = "unknown"
	WorkerNoIdentity WorkerObservation = "no_identity"
)

// ProbeWorker checks a recorded identity: a reused PID or another boot is
// lost; an identity that cannot be proven either way is unknown.
func ProbeWorker(p *ProcessIdentity) WorkerObservation {
	if p == nil || p.PID <= 1 {
		return WorkerNoIdentity
	}
	if p.Gone() {
		return WorkerLost
	}
	if p.StartTime == "" || processStartTime(p.PID) == "" {
		return WorkerUnknown
	}
	return WorkerAlive
}
