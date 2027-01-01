package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/nklisch/peeragent/internal/app"
	"github.com/nklisch/peeragent/internal/input"
	"github.com/nklisch/peeragent/internal/jobs"
	"github.com/nklisch/peeragent/internal/result"
)

func currentJob() (jobs.Store, string, error) {
	id, dir := os.Getenv("PEERAGENT_JOB_ID"), os.Getenv("PEERAGENT_JOB_DIR")
	if id == "" || dir == "" {
		return jobs.Store{}, "", fmt.Errorf("no current peeragent job; use your handback instead")
	}
	if err := jobs.ValidateID(id); err != nil {
		return jobs.Store{}, "", err
	}
	if !filepath.IsAbs(dir) || filepath.Base(dir) != id {
		return jobs.Store{}, "", fmt.Errorf("invalid PEERAGENT_JOB_DIR; use your handback instead")
	}
	store := jobs.LocalStore(filepath.Dir(dir))
	if _, err := store.Load(id); err != nil {
		return store, "", fmt.Errorf("load current job: %w", err)
	}
	return store, id, nil
}

func printUnreadNotice() error {
	if os.Getenv("PEERAGENT_JOB_ID") == "" && os.Getenv("PEERAGENT_JOB_DIR") == "" {
		return nil
	}
	store, id, err := currentJob()
	if err != nil {
		return err
	}
	m, err := store.Mailbox(id)
	if err != nil {
		return fmt.Errorf("read current job inbox: %w", err)
	}
	if n := m.UnreadCount(); n > 0 {
		fmt.Fprintf(os.Stderr, "peeragent: %d unread message(s): run peeragent inbox\n", n)
	}
	return nil
}

func listSessions(ctx context.Context, req input.Request) error {
	sessions, err := app.ListRegisteredSessions(ctx)
	if err != nil {
		return err
	}
	if req.JSON {
		encoder := json.NewEncoder(os.Stdout)
		for _, session := range sessions {
			if err := encoder.Encode(session); err != nil {
				return err
			}
		}
		return nil
	}
	_, err = fmt.Fprint(os.Stdout, app.FormatSessionsText(sessions, time.Now().UTC()))
	return err
}

func writeConversation(entries []jobs.Message, asJSON bool) error {
	encoder := json.NewEncoder(os.Stdout)
	for _, entry := range entries {
		if asJSON {
			if err := encoder.Encode(entry); err != nil {
				return err
			}
		} else {
			state, reason := "", ""
			if entry.Status != "" {
				state = " (" + entry.Status + ")"
			}
			if entry.Reason != "" {
				reason = " [" + entry.Reason + "]"
			}
			if _, err := fmt.Fprintf(os.Stdout, "%s %s from %s%s: %s%s\n", entry.Time.UTC().Format(time.RFC3339Nano), entry.Direction, entry.From, state, entry.Text, reason); err != nil {
				return err
			}
		}
	}
	return nil
}

func runMessageCommand(ctx context.Context, req input.Request) error {
	if req.MessageCommand == "messages" {
		if req.MessageAs != "" {
			entries, err := applicationService.AgentMessages(ctx, req.MessageAs)
			if err != nil {
				return err
			}
			return writeConversation(entries, req.JSON)
		}
		res, err := applicationService.JobMessages(ctx, app.JobRequest{CWD: req.CWD, JobID: req.MessageJobID})
		if err != nil {
			return err
		}
		if res.Status == result.StatusNotFound {
			return writeJobControlResult(ctx, req, res)
		}
		if res.Metadata.LookupWarning != "" {
			fmt.Fprintln(os.Stderr, res.Metadata.LookupWarning)
		}
		if res.Metadata.IndexedOnly {
			fmt.Fprintln(os.Stderr, "message history unavailable: only indexed job metadata remains")
		}
		return writeConversation(res.Conversation, req.JSON)
	}
	if req.MessageCommand == "tell" {
		if req.MessageAs != "" {
			from := app.CurrentClaudeSessionName()
			if from == "" {
				from = os.Getenv("HERDR_PANE_ID")
			}
			if from == "" {
				from = os.Getenv("PEERAGENT_JOB_ID")
			}
			receipt, err := applicationService.TellAgentWithReceipt(ctx, req.MessageAs, from, req.TaskText)
			if err != nil {
				return err
			}
			_, err = fmt.Fprintf(os.Stdout, "%sdelivered to agent %s; %s; the agent reads its inbox with peeragent inbox --as %s\n", receipt.Warning, receipt.Name, receipt.UnreadSummary(), receipt.Name)
			return err
		}
		from := os.Getenv("HERDR_PANE_ID")
		if from == "" {
			from = os.Getenv("PEERAGENT_JOB_ID")
		}
		receipt, err := applicationService.TellWithReceipt(ctx, app.JobRequest{CWD: req.CWD, JobID: req.MessageJobID}, from, req.TaskText)
		if err != nil {
			return err
		}
		if receipt.Asked != "" {
			fmt.Fprintf(os.Stderr, "job %s goes on as job %s; the message went there\n", receipt.Asked, receipt.JobID)
		}
		if receipt.Parked {
			_, err = fmt.Fprintf(os.Stdout, "queued on parked job %s until its wait ends (%s). To resume now and leave its wait set behind, run peeragent --resume-unread %s. Running jobs continue.\n", receipt.JobID, receipt.UnreadSummary(), receipt.JobID)
			return err
		}
		if jobs.IsTerminalStatus(receipt.Status) {
			_, err = fmt.Fprintf(os.Stdout, "queued for the session's next resume (%s) on job %s (%s, %s); %s\n", receipt.AgentSession, receipt.JobID, receipt.Agent, receipt.Status, receipt.UnreadSummary())
			return err
		}
		contextNote := ""
		if receipt.MessagingEnabled {
			contextNote = "; " + jobs.InboxReadContext
		}
		sourceNote := ""
		if strings.HasPrefix(receipt.MessagingSource, "inferred") {
			sourceNote = "; messaging enabled (" + receipt.MessagingSource + ")"
		}
		delivery := "delivered"
		if !receipt.MessagingEnabled {
			delivery = fmt.Sprintf("queued for the next --resume (%d pending)", receipt.InboxUnread)
		}
		if _, err := fmt.Fprintf(os.Stdout, "%s to job %s (%s, %s); %s%s%s\n", delivery, receipt.JobID, receipt.Agent, receipt.Status, receipt.UnreadSummary(), contextNote, sourceNote); err != nil {
			return err
		}
		if !receipt.MessagingEnabled {
			if _, err := fmt.Fprintln(os.Stderr, "warning: "+receipt.Warning); err != nil {
				return err
			}
		}
		return nil
	}
	if req.MessageCommand == "inbox" && req.MessageAs != "" {
		if err := jobs.TouchAgentMailbox(req.MessageAs); err != nil {
			return err
		}
		return jobs.ReadAgentInbox(req.MessageAs, func(entries []jobs.Message) error {
			encoder := json.NewEncoder(os.Stdout)
			for _, entry := range entries {
				if err := encoder.Encode(entry); err != nil {
					return err
				}
			}
			return nil
		})
	}
	if req.MessageCommand == "say" && req.MessageAs != "" {
		if m, err := jobs.AgentMailbox(req.MessageAs); err == nil {
			if n := m.UnreadCount(); n > 0 {
				fmt.Fprintf(os.Stderr, "peeragent: %d unread message(s): run peeragent inbox --as %s\n", n, req.MessageAs)
			}
		}
		receipt, err := applicationService.SayAs(ctx, req.MessageAs, req.MessageTo, req.TaskText)
		if err != nil {
			return err
		}
		if receipt.Status == "queued" {
			_, err = fmt.Fprintf(os.Stdout, "queued in agent %s outbox (inspect with peeragent messages --as %s): %s; no automatic retry\n", req.MessageAs, req.MessageAs, receipt.Reason)
		} else {
			_, err = fmt.Fprintln(os.Stdout, receipt.Reason)
		}
		return err
	}
	if req.MessageCommand == "say" && req.MessageTo != "" && os.Getenv("PEERAGENT_JOB_ID") == "" && os.Getenv("PEERAGENT_JOB_DIR") == "" {
		return fmt.Errorf("say --to outside a peeragent job requires --as <name>")
	}
	store, id, err := currentJob()
	if err != nil {
		return err
	}
	if req.MessageCommand == "say" {
		job, err := store.Load(id)
		if err != nil {
			return err
		}
		receipt, err := applicationService.SayTo(ctx, app.JobRequest{CWD: job.CWD, JobID: id}, req.MessageTo, req.TaskText)
		if err != nil {
			return err
		}
		if receipt.Status == "queued" {
			_, err = fmt.Fprintf(os.Stdout, "queued for launcher review via --result %s (conversation): %s; no automatic retry; continue independent work and include the question in your handback\n", id, receipt.Reason)
		} else {
			_, err = fmt.Fprintln(os.Stdout, receipt.Reason)
		}
		return err
	}
	return store.ReadInboxContext(ctx, id, func(entries []jobs.Message) error {
		encoder := json.NewEncoder(os.Stdout)
		for _, entry := range entries {
			if err := encoder.Encode(entry); err != nil {
				return err
			}
		}
		return nil
	})
}

// Commands that read their current job emit the notice from that locked
// snapshot. Other commands emit it before handling the request. The fallback
// covers a lookup error before the handler reaches its mailbox read.
type commandNoticeKey struct{}

func ensureCommandNotice(ctx context.Context) error {
	if ensure, ok := ctx.Value(commandNoticeKey{}).(func() error); ok {
		return ensure()
	}
	return nil
}

func commandMessaging(ctx context.Context) (context.Context, func() error, error) {
	if os.Getenv("PEERAGENT_JOB_ID") == "" && os.Getenv("PEERAGENT_JOB_DIR") == "" {
		return jobs.WithMailboxCommand(ctx, nil), func() error { return nil }, nil
	}
	store, id, err := currentJob()
	if err != nil {
		return ctx, nil, err
	}
	seen := false
	ctx = jobs.WithMailboxCommand(ctx, func(jobID string, m jobs.Mailbox) {
		if jobID != id || seen {
			return
		}
		seen = true
		if n := m.UnreadCount(); n > 0 {
			fmt.Fprintf(os.Stderr, "peeragent: %d unread message(s): run peeragent inbox\n", n)
		}
	})
	ensure := func() error {
		if seen {
			return nil
		}
		_, err := jobs.MailboxSnapshot(ctx, store, id)
		return err
	}
	ctx = context.WithValue(ctx, commandNoticeKey{}, ensure)
	return ctx, ensure, nil
}

func commandReadsCurrentMailbox(req input.Request) bool {
	id := os.Getenv("PEERAGENT_JOB_ID")
	if id == "" {
		return false
	}
	if req.MessageAs == "" && (req.MessageCommand == "say" || req.MessageCommand == "inbox") {
		return true
	}
	for _, candidate := range []string{req.StatusJobID, req.ResultJobID, req.WaitJobID} {
		if candidate == id {
			return true
		}
	}
	for _, refs := range [][]input.JobReference{req.StatusJobs, req.WaitAnyJobs} {
		for _, ref := range refs {
			if ref.JobID == id {
				return true
			}
		}
	}
	return false
}

// observedUnreadNotice is the invoking job's unread notice read lock-free:
// messages and cursor between two revision readings, nothing acknowledged
// or recovered on disk. A mailbox a writer is changing is reported unknown.
func observedUnreadNotice() func() error {
	done := false
	return func() error {
		if done || (os.Getenv("PEERAGENT_JOB_ID") == "" && os.Getenv("PEERAGENT_JOB_DIR") == "") {
			return nil
		}
		done = true
		if _, _, err := currentJob(); err != nil {
			return err
		}
		obs, err := jobs.ObserveJob(os.Getenv("PEERAGENT_JOB_DIR"), jobs.ObserveOptions{Mailbox: true})
		if err != nil {
			return fmt.Errorf("read current job inbox: %w", err)
		}
		switch {
		case obs.Messages == nil:
			fmt.Fprintln(os.Stderr, "peeragent: unread messages unknown (the mailbox was being written); run peeragent inbox")
		case obs.Messages.InboxUnread > 0:
			fmt.Fprintf(os.Stderr, "peeragent: %d unread message(s): run peeragent inbox\n", obs.Messages.InboxUnread)
		}
		return nil
	}
}
