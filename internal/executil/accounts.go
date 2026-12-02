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

// JobID returns the job's id, when ctx belongs to a job.
func JobID(ctx context.Context) string {
	job, _ := ctx.Value(jobContextKey{}).(jobContext)
	return job.ID
}
