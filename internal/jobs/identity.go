package jobs

import (
	"encoding/json"
	"os"
	"sync"
)

// ProcessIdentity distinguishes a worker from a later process reusing its PID.
// An unavailable probe is unknown, never evidence that a live worker died.
type ProcessIdentity struct {
	PID       int    `json:"pid"`
	BootID    string `json:"boot_id,omitempty"`
	StartTime string `json:"start_time,omitempty"`
}

func IdentifyProcess(pid int) ProcessIdentity {
	return ProcessIdentity{PID: pid, BootID: bootID(), StartTime: processStartTime(pid)}
}

var (
	selfLockOwnerOnce sync.Once
	selfLockOwnerLine []byte
)

// selfLockOwnerBytes returns the JSON owner line for this process, computed
// once because PID, boot ID, and process start time are immutable for the
// lifetime of the process.
func selfLockOwnerBytes() []byte {
	selfLockOwnerOnce.Do(func() {
		owner, _ := json.Marshal(lockOwner{IdentifyProcess(os.Getpid()), describeProcess(os.Args)})
		selfLockOwnerLine = append(owner, '\n')
	})
	return selfLockOwnerLine
}

func (p ProcessIdentity) Gone() bool {
	if p.BootID != "" {
		if boot := bootID(); boot != "" && boot != p.BootID {
			return true
		}
	}
	if p.PID <= 1 {
		return false
	}
	if !ProcessExists(p.PID) {
		return true
	}
	start := processStartTime(p.PID)
	return p.StartTime != "" && start != "" && start != p.StartTime
}

// WorkerGone leaves launch's short pre-PID window alone. Legacy records can
// prove death by PID absence, but cannot prove that a reused PID is their worker.
func (s Store) WorkerGone(job Job) (bool, error) {
	if job.Worker != nil {
		return job.Worker.Gone(), nil
	}
	pid, err := s.ReadPID(job.ID)
	if os.IsNotExist(err) {
		// No worker registered: the start is abandoned once its starter is
		// provably gone. A claimed resume's unstarted job belongs to its
		// follower (turns.go followClaim), and a record with no starter is
		// an older start that needs inspection, never an age cutoff.
		return job.ResumeOf == nil && s.StartOf(job) == StartAbandoned, nil
	}
	if err != nil {
		return false, err
	}
	return !ProcessExists(pid), nil
}
