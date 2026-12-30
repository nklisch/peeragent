package jobs

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// ProcessIdentity distinguishes a worker from a later process reusing its PID.
// An unavailable probe is unknown, never evidence that a live worker died.
type ProcessIdentity struct {
	PID       int    `json:"pid"`
	BootID    string `json:"boot_id,omitempty"`
	StartTime string `json:"start_time,omitempty"`
	PIDNS     string `json:"pid_ns,omitempty"`
}

// WorkerCheck records what a worker liveness check observed so a seal explains
// itself afterwards.
type WorkerCheck struct {
	Gone      bool   `json:"gone"`
	Evidence  string `json:"evidence"`
	LockState string `json:"lock_state,omitempty"`
	PIDExists *bool  `json:"pid_exists,omitempty"`
	PIDDetail string `json:"pid_detail,omitempty"`
	BootID    string `json:"boot_id,omitempty"`
	PIDNS     string `json:"pid_ns,omitempty"`
	StartTime string `json:"start_time,omitempty"`
}

// SealRecord identifies who sealed a job as interrupted/abandoned and what
// evidence they saw at that moment.
type SealRecord struct {
	At     time.Time       `json:"at"`
	By     ProcessIdentity `json:"by"`
	Caller string          `json:"caller,omitempty"`
	Reason string          `json:"reason"`
	Check  WorkerCheck     `json:"check"`
}

func IdentifyProcess(pid int) ProcessIdentity {
	return ProcessIdentity{
		PID:       pid,
		BootID:    bootID(),
		StartTime: processStartTime(pid),
		PIDNS:     pidNamespace(pid),
	}
}

// DescribeCaller summarizes os.Args for audit records without capturing raw prompts.
func DescribeCaller(args []string) string {
	if len(args) == 0 {
		return ""
	}
	parts := []string{filepath.Base(args[0])}
	for i := 1; i < len(args) && len(parts) < 6; i++ {
		arg := args[i]
		if arg == "" || strings.ContainsAny(arg, "\n\r") {
			continue
		}
		if strings.HasPrefix(arg, "-") {
			parts = append(parts, arg)
			// Include safe flag values like job IDs or short tokens, never arbitrary prompts.
			if i+1 < len(args) && (arg == "--status" || arg == "--result" || arg == "--wait" || arg == "--cancel" || arg == "--job-run" || arg == "--follow-job") {
				if ValidateID(args[i+1]) == nil {
					parts = append(parts, args[i+1])
					i++
				}
			}
			continue
		}
		if len(parts) == 1 && !strings.Contains(arg, " ") && len(arg) <= 32 {
			parts = append(parts, arg)
			if i+1 < len(args) && ValidateID(args[i+1]) == nil {
				parts = append(parts, args[i+1])
				i++
			}
		}
	}
	return strings.Join(parts, " ")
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

func (p ProcessIdentity) Check() WorkerCheck {
	boot := bootID()
	selfNS := selfPIDNamespace()
	check := WorkerCheck{BootID: boot, PIDNS: selfNS}
	if p.BootID != "" && boot != "" && boot != p.BootID {
		check.Gone = true
		check.Evidence = "boot_id_mismatch"
		return check
	}
	if p.PID <= 1 {
		check.Evidence = "invalid_pid"
		return check
	}
	// A caller in a different PID namespace (or a nested namespace checking a
	// legacy record with no PIDNS) cannot observe the worker via kill(pid, 0).
	if p.PIDNS != "" {
		if selfNS == "" || selfNS != p.PIDNS {
			check.Evidence = "pid_namespace_mismatch"
			return check
		}
	} else if inNestedPIDNamespace() {
		check.Evidence = "caller_in_nested_pid_namespace"
		return check
	}
	exists, known, detail := processStatus(p.PID)
	check.PIDDetail = detail
	if !known {
		check.Evidence = "pid_probe_unknown"
		return check
	}
	check.PIDExists = &exists
	if !exists {
		check.Gone = true
		check.Evidence = "pid_" + detail
		return check
	}
	start := processStartTime(p.PID)
	check.StartTime = start
	if p.StartTime != "" && start != "" && start != p.StartTime {
		check.Gone = true
		check.Evidence = "start_time_mismatch"
		return check
	}
	check.Evidence = "pid_alive"
	return check
}

func (p ProcessIdentity) Gone() bool { return p.Check().Gone }

// CheckWorker evaluates whether job's worker is provably gone and returns the
// exact evidence observed. A held worker.lock proves the worker is alive across
// PID namespaces; an unobservable process or unreadable lock stays unknown.
func (s Store) CheckWorker(job Job) (WorkerCheck, error) {
	dir, dirErr := s.jobDir(job.ID)
	lockState := WorkerLockUnknown
	if dirErr == nil {
		lockState = ProbeWorkerLock(dir)
	}
	if lockState == WorkerLockHeld {
		return WorkerCheck{
			Gone:      false,
			Evidence:  "worker_lock_held",
			LockState: lockState,
			BootID:    bootID(),
			PIDNS:     selfPIDNamespace(),
		}, nil
	}
	if job.Worker != nil {
		if job.WorkerLock {
			if lockState == WorkerLockFree {
				check := job.Worker.Check()
				check.Gone = true
				check.Evidence = "worker_lock_free"
				check.LockState = lockState
				return check, nil
			}
			// Worker recorded a lifetime lock, but we could not prove it free.
			// Only a different boot proves death; anything else is unknown.
			boot := bootID()
			if job.Worker.BootID != "" && boot != "" && boot != job.Worker.BootID {
				return WorkerCheck{
					Gone:      true,
					Evidence:  "boot_id_mismatch",
					LockState: lockState,
					BootID:    boot,
					PIDNS:     selfPIDNamespace(),
				}, nil
			}
			return WorkerCheck{
				Gone:      false,
				Evidence:  "worker_lock_" + lockState,
				LockState: lockState,
				BootID:    boot,
				PIDNS:     selfPIDNamespace(),
			}, nil
		}
		check := job.Worker.Check()
		check.LockState = lockState
		return check, nil
	}
	pid, err := s.ReadPID(job.ID)
	if os.IsNotExist(err) {
		// No worker registered: the start is abandoned once its starter is
		// provably gone. A claimed resume's unstarted job belongs to its
		// follower (turns.go followClaim), and a record with no starter is
		// an older start that needs inspection, never an age cutoff.
		if job.ResumeOf == nil && s.StartOf(job) == StartAbandoned {
			check := job.Starter.Check()
			check.Gone = true
			check.Evidence = "starter_gone:" + check.Evidence
			check.LockState = lockState
			return check, nil
		}
		return WorkerCheck{
			Gone:      false,
			Evidence:  "no_worker_registered",
			LockState: lockState,
			BootID:    bootID(),
			PIDNS:     selfPIDNamespace(),
		}, nil
	}
	if err != nil {
		return WorkerCheck{}, err
	}
	check := ProcessIdentity{PID: pid}.Check()
	check.LockState = lockState
	return check, nil
}

// WorkerGone leaves launch's short pre-PID window alone. Legacy records can
// prove death by PID absence, but cannot prove that a reused PID is their worker.
func (s Store) WorkerGone(job Job) (bool, error) {
	check, err := s.CheckWorker(job)
	return check.Gone, err
}
