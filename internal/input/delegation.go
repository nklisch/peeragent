package input

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/nklisch/peeragent/internal/jobs"
)

// Delegation is the shared request contract used by every inbound delegation
// adapter. CLI job-control fields intentionally live on Request instead: they
// describe how to inspect a job, not work to send to a target agent.
type Delegation struct {
	Image                  *jobs.ImageSpec
	NoPreamble             bool
	KeepTerminalEnv        bool
	AllowConcurrentSession bool
	// IfIdle refuses a resume of a session with a running or a parked turn.
	IfIdle bool
	RetryCapacity          int
	CapacityBackoff        time.Duration
	TaskText               string
	CWD                    string
	Agent                  string
	FullAccess             bool
	Profile                string
	Effort                 string
	Model                  string
	InheritEffort          bool
	InheritModel           bool
	// InheritAccess is a resume that named no access mode (--full-access,
	// --sandbox): it runs with the access of the session's latest job.
	InheritAccess bool
	Resume        string
	// Account pins a Gemini job to one pool account; ResumeAccount is the
	// account a resumed session lives on, found at launch.
	Account       string
	ResumeAccount string
	// Key is the caller's key for this launch: a second launch with the same
	// key returns the first job instead of starting another turn.
	Key string
	// Returns is the kind of report the turn hands back with finish --report.
	Returns string
	// JobID is an id allocated before the launch, recorded elsewhere first (a
	// resume claim); ResumeOf is the suspended turn the launch resumes.
	JobID    string
	ResumeOf *jobs.JobRef
	// UnreadJobID ties --resume-unread to the turn whose mail prompted the launch.
	UnreadJobID string
	// FollowerUnit carries the per-job follower user service across resumes so
	// listeners on any turn of the chain know the unit following it.
	FollowerUnit string
	// Origin is the job whose work a fresh continuation carries on, and
	// InboxFrom the jobs whose unread mail it carries as pending messages.
	Origin    *jobs.JobRef
	InboxFrom []jobs.InboxSource
}

// NormalizeDelegation applies boundary defaults and validation for direct and
// persisted delegation requests. Keeping this at one boundary prevents async
// jobs from accepting a target/model combination the CLI rejects.
func NormalizeDelegation(raw Delegation, getwd func() (string, error)) (Delegation, error) {
	raw.TaskText = strings.TrimSpace(raw.TaskText)
	if raw.TaskText == "" {
		return Delegation{}, errors.New("no task text supplied")
	}

	raw.CWD = strings.TrimSpace(raw.CWD)
	if raw.CWD == "" {
		if getwd == nil {
			return Delegation{}, errors.New("resolve cwd: working-directory resolver is nil")
		}
		cwd, err := getwd()
		if err != nil {
			return Delegation{}, fmt.Errorf("resolve cwd: %w", err)
		}
		raw.CWD = cwd
	}

	absolute, err := filepath.Abs(raw.CWD)
	if err != nil {
		return Delegation{}, fmt.Errorf("resolve absolute cwd: %w", err)
	}
	raw.CWD = absolute

	agent, err := normalizeAgent(raw.Agent)
	if err != nil {
		return Delegation{}, err
	}
	raw.Agent = agent

	raw.Resume = strings.TrimSpace(raw.Resume)
	// Remember omissions before defaults erase the distinction between an
	// explicit override and a resume that should inherit its previous options.
	raw.InheritEffort = raw.InheritEffort || raw.Resume != "" && strings.TrimSpace(raw.Effort) == ""
	raw.InheritModel = raw.InheritModel || raw.Resume != "" && strings.TrimSpace(raw.Model) == ""
	raw.Model, raw.Effort, err = NormalizeModelAndEffort(raw.Agent, raw.Model, raw.Effort)
	if err != nil {
		return Delegation{}, err
	}
	raw.Profile = strings.TrimSpace(raw.Profile)
	if raw.Key != "" {
		if err := jobs.ValidateKey(raw.Key); err != nil {
			return Delegation{}, err
		}
	}
	raw.Returns = strings.TrimSpace(raw.Returns)
	if raw.Returns != "" {
		if err := jobs.ValidateReportKind(raw.Returns); err != nil {
			return Delegation{}, fmt.Errorf("--returns: %w", err)
		}
	}
	raw.Account = strings.TrimSpace(raw.Account)
	if raw.Account != "" {
		if raw.Agent != "gemini" && raw.Agent != "codex" {
			return Delegation{}, errors.New("--account selects a Gemini or Codex pool account and needs --agent gemini or --agent codex")
		}
		if !validAccountName(raw.Account) {
			poolCmd := "agy-pool"
			if raw.Agent == "codex" {
				poolCmd = "codex-pool"
			}
			return Delegation{}, fmt.Errorf("--account %q is not an account name; `peeragent %s status` lists them", raw.Account, poolCmd)
		}
	}
	return raw, nil
}

// NormalizeModelAndEffort validates the pair after resume inheritance as well
// as at the input boundary, since a partial override can change its validity.
func NormalizeModelAndEffort(agent, model, effort string) (string, string, error) {
	model, err := normalizeModel(agent, model)
	if err != nil {
		return "", "", err
	}

	effort, err = normalizeEffort(agent, model, effort)
	if err != nil {
		return "", "", err
	}
	return model, effort, nil
}
