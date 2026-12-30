package result

import (
	"fmt"
	"strings"
	"time"

	"github.com/nklisch/peeragent/internal/executil"
	"github.com/nklisch/peeragent/internal/heavy"
	"github.com/nklisch/peeragent/internal/jobs"
)

type Status string

const (
	StatusNotFound     Status = "not_found"
	StatusAuthRequired Status = "auth_required"
	StatusInterrupted  Status = "interrupted"
	StatusCapacity     Status = "capacity_exhausted"
	StatusUsageLimited Status = "usage_limited"
	StatusOutputLimit  Status = "output_limit"
	StatusSuccess      Status = "success"
	StatusFailed       Status = "failed"
	StatusBlocked      Status = "blocked"
	// StatusRefused is a launch that started nothing. It has no job, and its
	// summary spells out no other job's id: a caller that reads the id out of
	// the output would take that one for its own.
	StatusRefused   Status = "refused"
	StatusCancelled Status = "cancelled"
	StatusRunning   Status = "running"
	// StatusUnreadable is a listed job whose record could not be read, with
	// no indexed state to show instead; JobStatus.ReadError says why.
	StatusUnreadable Status = "unreadable"
)

// Result is the public result contract. FinalMessage is the job's complete
// final agent message, or null while running, after a failed or resumable stop, or when
// the target produced no message. Summary and Details keep their established shapes.
type Result struct {
	JobID             string         `json:"job_id,omitempty"`
	FailureReason     string         `json:"failure_reason,omitempty"`
	Failure           string         `json:"failure,omitempty"`
	PendingHeavySteps []heavy.Step   `json:"pending_heavy_steps,omitempty"`
	Status            Status         `json:"status"`
	Summary           string         `json:"summary"`
	FinalMessage      *string        `json:"final_message"`
	ChangedFiles      []string       `json:"changed_files"`
	Verification      []Verification `json:"verification"`
	Details           string         `json:"details,omitempty"`
	Conversation      []jobs.Message `json:"conversation,omitempty"`
	// InboxUnread counts messages sent to the job that it never read, and
	// OldestUnreadAge how long the oldest has waited. On a finished job they
	// mean its result may ignore direction it was sent: the summary then
	// opens with an UNREAD line and --wait exits ExitUnread.
	InboxUnread     int      `json:"inbox_unread"`
	OldestUnreadAge string   `json:"oldest_unread_age,omitempty"`
	Metadata        Metadata `json:"metadata"`
	// TurnEnd is the turn's sealed end once the job ended: suspended with its
	// wait set, finished with the report it declared, canceled, limited or
	// failed. While it runs, WaitSet and Report are what it registered so far.
	TurnEnd *jobs.TurnEnd    `json:"turn_end,omitempty"`
	WaitSet *jobs.WaitSet    `json:"wait_set,omitempty"`
	Report  *jobs.TurnReport `json:"report,omitempty"`
	// Resume is a suspended turn's one resume; ResumeOf the turn this job resumes.
	Resume   *jobs.ResumeClaim `json:"resume,omitempty"`
	ResumeOf *jobs.JobRef      `json:"resume_of,omitempty"`
	// ContinuedBy is the next job of a suspended turn's session when that
	// session went on without its resume claim (resumed by hand): the turn
	// counts as resumed, and no follower resumes it again.
	ContinuedBy *jobs.JobRef `json:"continued_by,omitempty"`
	// Followers are the living followers noted on a parked turn nobody has
	// resumed, an empty list when none is; WaitsOn is what it waits on.
	Followers *[]jobs.Follower  `json:"followers,omitempty"`
	WaitsOn   []jobs.WaitMember `json:"waits_on,omitempty"`
	// KeyReused says a launch's caller key already named this job, so no
	// second turn started.
	KeyReused bool `json:"key_reused,omitempty"`
}

type Verification struct {
	Command string `json:"command"`
	Status  string `json:"status"`
	Output  string `json:"output,omitempty"`
}

type Metadata struct {
	MemoryGuard      string                `json:"memory_guard,omitempty"`
	Memory           *executil.MemoryStats `json:"memory,omitempty"`
	LeftRunning      []string              `json:"left_running,omitempty"`
	LookupWarning    string                `json:"lookup_warning,omitempty"`
	IndexedOnly      bool                  `json:"indexed_only,omitempty"`
	StartedAt        *time.Time            `json:"started_at,omitempty"`
	FinishedAt       *time.Time            `json:"finished_at,omitempty"`
	StopReason       string                `json:"stop_reason,omitempty"`
	StopMessage      string                `json:"stop_message,omitempty"`
	Seal             *jobs.SealRecord      `json:"seal,omitempty"`
	MessagingSource  string                `json:"messaging_source,omitempty"`
	MessagingWarning string                `json:"messaging_warning,omitempty"`
	Version          string                `json:"version"`
	MessagingEnabled bool                  `json:"messaging_enabled"`
	*jobs.MessageStats
	KeepTerminalEnv bool       `json:"keep_terminal_env,omitempty"`
	LastEventAt     *time.Time `json:"last_event_at,omitempty"`
	LastMessage     string     `json:"last_message,omitempty"`
	MessagePath     string     `json:"message_path,omitempty"`
	FinalReceived   bool       `json:"final_received,omitempty"`
	IndexWarning    string     `json:"index_warning,omitempty"`
	ResumeWarning   string     `json:"resume_warning,omitempty"`
	// RecordWarning says which side record of the run could not be written.
	RecordWarning   string `json:"record_warning,omitempty"`
	CapacityRetries int    `json:"capacity_retries,omitempty"`
	// UsageResetsAt is when a usage_limited stop's quota resets, when the
	// target named it; an orchestrator marks the source down until then.
	UsageResetsAt *time.Time `json:"usage_resets_at,omitempty"`
	CWD           string     `json:"cwd,omitempty"`
	Agent         string     `json:"agent,omitempty"`
	Access        string     `json:"access,omitempty"`
	Profile       string     `json:"profile,omitempty"`
	Effort        string     `json:"effort,omitempty"`
	Model         string     `json:"model,omitempty"`
	ExitCode      int        `json:"exit_code"`
	AgentSession  string     `json:"agent_session,omitempty"`
	JobID         string     `json:"job_id,omitempty"`
	LogPath       string     `json:"log_path,omitempty"`
	// AgentLogPath is the target's own log of the attempt that produced this
	// result (Antigravity's ACP server log or Claude's raw JSON result), kept
	// in the job folder.
	AgentLogPath string `json:"agent_log_path,omitempty"`
	// UsageScope is set on a stop the account pool decided:
	// "pool" when no account in it has room for the model, "account" for a
	// job pinned with --account.
	UsageScope string `json:"usage_scope,omitempty"`
	UsageGroup string `json:"usage_group,omitempty"`
	// Account is the pool account that served the job's last attempt, and
	// Attempts each attempt across the pool's accounts.
	Account string `json:"account,omitempty"`
	// SessionAccount is the pool account AgentSession lives on, where a
	// --resume goes; empty for agy's own sign-in.
	SessionAccount string                    `json:"session_account,omitempty"`
	Attempts       []executil.AccountAttempt `json:"attempts,omitempty"`
	// BeforeWork says the run failed before the agent ran a tool or wrote a
	// word, so nothing of its turn is lost and its prompt can be sent again.
	BeforeWork bool `json:"before_work,omitempty"`
	// Usage is the token usage reported by the target for this attempt, when
	// its result envelope carries one.
	Usage *executil.TokenUsage `json:"usage,omitempty"`
	// WaitCommand is how a caller waits on a launched job: it follows the job
	// through each suspended turn's resume to its hand-off.
	WaitCommand string `json:"wait_command,omitempty"`
	// FollowerUnit is the systemd user service following this job from launch
	// to report, when launched with a declared report (--returns).
	FollowerUnit string `json:"follower_unit,omitempty"`
}

// ExitUnread is the exit code of --wait and --wait-any when the job they
// return ended with messages to it that it never read.
const ExitUnread = 5

// ExitResultNotKept is the exit code of --wait, --wait-any and --result when
// the job ended with its record folder gone, most often its worktree removed,
// and its final result was not kept: no final message or exit code survives.
const ExitResultNotKept = 6

// Stop reasons of a job that ended with its record folder gone and no result kept.
const (
	StopWorktreeRemoved = "worktree_removed"
	StopRecordRemoved   = "job_record_removed"
)

// ResultNotKept reports a job read from the per-user index that ended with its
// record folder and left no final result.
func ResultNotKept(res Result) bool {
	return res.Metadata.IndexedOnly && res.Status != StatusRunning &&
		(res.Metadata.StopReason == StopWorktreeRemoved || res.Metadata.StopReason == StopRecordRemoved)
}

// EndedUnread reports a finished job with unread messages addressed to it.
func EndedUnread(res Result) bool {
	return res.Status != StatusRunning && !res.Metadata.IndexedOnly && res.InboxUnread > 0
}

// UnreadSummary is the first line of a finished job's summary when messages
// sent to it were never read.
func UnreadSummary(jobID, session string, stats jobs.MessageStats) string {
	noun := "messages"
	if stats.InboxUnread == 1 {
		noun = "message"
	}
	line := fmt.Sprintf("UNREAD: %d %s to this job were never read (oldest %s); its result may ignore them.", stats.InboxUnread, noun, stats.UnreadAge())
	if stats.InboxUnread == 1 {
		line = strings.Replace(line, " were never read", " was never read", 1)
	}
	if session == "" {
		return line + " It recorded no agent session to resume; read them with peeragent messages " + jobID + " and start a fresh job."
	}
	return line + " Resume with: peeragent --resume-unread " + jobID + " (resumes session " + session + " with them as its prompt)"
}
