package executil

import (
	"context"
	"time"
)

// AccountAttempt is one attempt of a job on one account of an account pool.
type AccountAttempt struct {
	Account      string    `json:"account"`
	AgentSession string    `json:"agent_session,omitempty"`
	Outcome      string    `json:"outcome"`
	Message      string    `json:"message,omitempty"`
	BeforeWork   bool      `json:"before_work,omitempty"`
	ResetsAt     time.Time `json:"resets_at,omitzero"`
	StartedAt    time.Time `json:"started_at"`
	FinishedAt   time.Time `json:"finished_at"`
}

// RecordPoolReturn fills a quota attempt from the next placement decision.
// A successful handoff means the pool had room at the end of the attempt.
// The provider's own retry message can name a much later account deadline.
func RecordPoolReturn(attempts []AccountAttempt, at time.Time) {
	if len(attempts) == 0 {
		return
	}
	last := &attempts[len(attempts)-1]
	if last.Outcome != "quota" {
		return
	}
	last.Message = "account reached its usage limit"
	if at.IsZero() {
		at = last.FinishedAt
	}
	last.ResetsAt = at
}

// JobID returns the job's id, when ctx belongs to a job.
func JobID(ctx context.Context) string {
	job, _ := ctx.Value(jobContextKey{}).(jobContext)
	return job.ID
}
