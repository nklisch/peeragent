package result

import (
	"bytes"
	"fmt"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/nklisch/peeragent/internal/jobs"
)

// JobStatus is the compact multi-job status contract; single-job status keeps
// using Result for compatibility with existing hosts.
type JobStatus struct {
	LookupWarning    string     `json:"lookup_warning,omitempty"`
	IndexedOnly      bool       `json:"indexed_only,omitempty"`
	IndexWarning     string     `json:"index_warning,omitempty"`
	FinishedAt       *time.Time `json:"finished_at,omitempty"`
	FailureReason    string     `json:"failure_reason,omitempty"`
	Failure          string     `json:"failure,omitempty"`
	Version          string     `json:"version"`
	Agent            string     `json:"agent"`
	MessagingEnabled bool       `json:"messaging_enabled"`
	MessagingSource  string     `json:"messaging_source,omitempty"`
	MessagingWarning string     `json:"messaging_warning,omitempty"`
	jobs.MessageStats
	KeepTerminalEnv bool       `json:"keep_terminal_env,omitempty"`
	LastEventAt     *time.Time `json:"last_event_at,omitempty"`
	LastMessage     string     `json:"last_message,omitempty"`
	Summary         string     `json:"summary,omitempty"`
	JobID           string     `json:"job_id"`
	Status          Status     `json:"status"`
	Model           string     `json:"model"`
	Effort          string     `json:"effort"`
	AgentSession    string     `json:"agent_session"`
	StartedAt       time.Time  `json:"started_at"`
	CapacityBackoff bool       `json:"capacity_backoff"`
	FinalReceived   bool       `json:"final_received"`
	HeadCommit      string     `json:"head_commit,omitempty"`
	CWD             string     `json:"cwd"`
	// ReadError is what could not be read of this job's record; the row
	// shows what was read before it, or the job's indexed state.
	ReadError string `json:"read_error,omitempty"`
	// TurnEnd is the kind of the turn's end once it ended, and ResumedBy the
	// job that resumed it when it suspended.
	TurnEnd   string `json:"turn_end,omitempty"`
	ResumedBy string `json:"resumed_by,omitempty"`
	// Followers and WaitsOn stand on a parked turn nobody has resumed, as in
	// Result.
	Followers *[]jobs.Follower  `json:"followers,omitempty"`
	WaitsOn   []jobs.WaitMember `json:"waits_on,omitempty"`
}

func FormatJobStatuses(records []JobStatus) string {
	var out bytes.Buffer
	w := tabwriter.NewWriter(&out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "JOB\tSTATUS\tAGENT\tMODEL\tEFFORT\tAGENT_SESSION\tSTARTED\tFINISHED\tCAPACITY_BACKOFF\tHEAD\tLAST_EVENT\tLAST_MESSAGE\tINBOX_UNREAD\tOLDEST_UNREAD\tMESSAGING\tOUTBOX_SENT\tLAST_MESSAGE_AT\tNOTE")
	for _, r := range records {
		note := r.Summary
		// A folder whose jobs could not be listed has no job: name the folder.
		if r.JobID == "" && r.CWD != "" {
			if note != "" {
				note += "; "
			}
			note += "folder " + r.CWD
		}
		if r.ReadError != "" {
			if note != "" {
				note += "; "
			}
			note += "could not read: " + r.ReadError
		}
		if r.LookupWarning != "" {
			note += "; " + r.LookupWarning
		}
		if r.FinalReceived {
			if note != "" {
				note += "; "
			}
			note += "final message received, process still alive"
		}
		if r.IndexWarning != "" {
			if note != "" {
				note += "; "
			}
			note += r.IndexWarning
		}
		if r.MessagingWarning != "" {
			if note != "" {
				note += "; "
			}
			note += r.MessagingWarning
		}
		if strings.HasPrefix(r.MessagingSource, "inferred") {
			if note != "" {
				note += "; "
			}
			note += r.MessagingSource
		}
		if r.InboxUnread > 0 && r.MessagingEnabled {
			if note != "" {
				note += "; "
			}
			note += jobs.InboxReadContext
		}
		if r.KeepTerminalEnv {
			if note != "" {
				note += "; "
			}
			note += "terminal environment retained"
		}
		lastEvent := ""
		if r.LastEventAt != nil {
			lastEvent = r.LastEventAt.UTC().Format(time.RFC3339Nano)
		}
		lastMessage := ""
		if r.LastMessageAt != nil {
			lastMessage = r.LastMessageAt.UTC().Format(time.RFC3339Nano)
		}
		finished := ""
		if r.FinishedAt != nil {
			finished = r.FinishedAt.UTC().Format(time.RFC3339)
		}
		id, started := r.JobID, "-"
		if id == "" {
			id = "-"
		}
		if !r.StartedAt.IsZero() {
			started = r.StartedAt.UTC().Format(time.RFC3339)
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%t\t%s\t%s\t%s\t%d\t%s\t%t\t%d\t%s\t%s\n", id, r.Status, r.Agent, r.Model, r.Effort, r.AgentSession, started, finished, r.CapacityBackoff, r.HeadCommit, lastEvent, r.LastMessage, r.InboxUnread, oldestUnreadAge(r.MessageStats), r.MessagingEnabled, r.OutboxSent, lastMessage, note)
	}
	_ = w.Flush()
	return out.String()
}

func oldestUnreadAge(stats jobs.MessageStats) string {
	if stats.InboxUnread == 0 {
		return ""
	}
	return stats.UnreadAge()
}
