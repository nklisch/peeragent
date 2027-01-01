package main

import (
	"context"
	"fmt"
	"path/filepath"

	"github.com/nklisch/peeragent/internal/jobs"
)

// resumeUnreadPrompt precedes the unread messages a --resume carries into the
// next turn's prompt (see app.PrepareTurnInbox).
const resumeUnreadPrompt = "Your last turn ended without reading the messages from the orchestrator below. Read each one, revise what you did to follow them, and hand back again."

// resumeUnreadArgs turns `--resume-unread JOB [--cwd DIR] [launch flags]` into
// the async resume of that job's session. The resume carries every unread
// message from the session's earlier jobs, so the prompt only points at them.
func resumeUnreadArgs(ctx context.Context, args []string) ([]string, error) {
	if len(args) == 0 || len(args[0]) == 0 || args[0][0] == '-' {
		return nil, &usageError{}
	}
	id := args[0]
	if err := jobs.ValidateID(id); err != nil {
		return nil, err
	}
	var cwd string
	var rest []string
	for i := 1; i < len(args); i++ {
		if args[i] == "--cwd" && i+1 < len(args) {
			cwd = args[i+1]
			i++
			continue
		}
		if args[i] == "--async" {
			return nil, fmt.Errorf("--resume-unread already runs asynchronously. Use peeragent --resume-unread %s", id)
		}
		rest = append(rest, args[i])
	}
	if cwd == "" {
		found, err := jobs.LookupJob(id)
		if err != nil {
			return nil, fmt.Errorf("lookup job %s (use --cwd to override): %w", id, err)
		}
		cwd = found
	}
	cwd, err := filepath.Abs(cwd)
	if err != nil {
		return nil, err
	}
	store := jobs.NewStore(cwd)
	job, err := store.Load(id)
	if err != nil {
		return nil, fmt.Errorf("load job %s: %w", id, err)
	}
	if !jobs.IsTerminalStatus(job.Status) {
		return nil, fmt.Errorf("job %s is %s; peeragent tell reaches it while it runs", id, job.Status)
	}
	m, err := jobs.MailboxSnapshot(ctx, store, id)
	if err != nil {
		return nil, fmt.Errorf("read job %s mailbox: %w", id, err)
	}
	if m.UnreadCount() == 0 {
		return nil, fmt.Errorf("job %s has no unread messages; resume it with peeragent --resume", id)
	}
	session := job.Session()
	if session == "" {
		return nil, fmt.Errorf("job %s recorded no agent session to resume; read its messages with peeragent messages %s", id, id)
	}
	dir := job.CWD
	if dir == "" {
		dir = cwd
	}
	resumed := []string{"--resume", session, "--agent", job.Spec.Agent, "--cwd", dir, "--async"}
	if job.Spec.Profile != "" {
		resumed = append(resumed, "--profile", job.Spec.Profile)
	}
	resumed = append(resumed, rest...)
	return append(resumed, "--", resumeUnreadPrompt), nil
}
