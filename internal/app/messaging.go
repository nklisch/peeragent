package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/nklisch/peeragent/internal/executil"
	"github.com/nklisch/peeragent/internal/jobs"
	"github.com/nklisch/peeragent/internal/result"
)

// LauncherChannel is kept out of public job/result metadata. A job's record
// names its launcher's inbox but never holds the inbox's token: agents read
// records. The token stays in the session registry, one file per live session.
type LauncherChannel struct {
	ClaudeSocket string `json:"claude_socket,omitempty"`
	// ClaudeToken is only read, from the record of a job launched before
	// v0.42.7; FinishJob drops it.
	ClaudeToken   string            `json:"claude_token,omitempty"`
	ClaudeSession string            `json:"claude_session,omitempty"`
	PeerJob       *jobs.InboxSource `json:"peer_job,omitempty"`
}

func recordLauncher(job jobs.Job) error {
	var channel LauncherChannel
	// A launcher that is itself a peer job already has an unambiguous inbox.
	// Do not use Claude addresses it might have inherited from an ancestor.
	parentID, dir := os.Getenv("PEERAGENT_JOB_ID"), os.Getenv("PEERAGENT_JOB_DIR")
	if parentID != "" && filepath.IsAbs(dir) && filepath.Base(dir) == parentID {
		parent, err := (jobs.Store{Root: filepath.Dir(dir)}).Load(parentID)
		if err == nil {
			channel.PeerJob = &jobs.InboxSource{JobID: parent.ID, CWD: parent.CWD}
		}
	}
	claude := isClaudeCodeEnv()
	if claude {
		channel.ClaudeSocket = os.Getenv("CLAUDE_CODE_MESSAGING_SOCKET")
		// Best effort: without the registry's token a question is queued.
		_ = RegisterCurrentClaudeSession()
		channel.ClaudeSession = os.Getenv("CLAUDE_CODE_SESSION_ID")
	}
	if channel.ClaudeSocket == "" && channel.PeerJob == nil && job.ResumeOf != nil {
		// Followed from outside a Claude session: its questions still go to
		// whoever launched the turn it resumes.
		var earlier LauncherChannel
		prior := jobs.NewStore(job.ResumeOf.CWD)
		if turn, err := prior.Load(job.ResumeOf.ID); err == nil {
			if data, err := os.ReadFile(launcherFile(turn)); err == nil && json.Unmarshal(data, &earlier) == nil {
				earlier.ClaudeToken = ""
				channel = earlier
			}
		}
	}
	if channel.ClaudeSocket == "" && channel.PeerJob == nil {
		return nil
	}
	data, err := json.Marshal(channel)
	if err != nil {
		return err
	}
	return jobs.AtomicWriteFile(launcherFile(job), data, 0o600)
}

func launcherFile(job jobs.Job) string {
	return filepath.Join(filepath.Dir(job.LogPath), "launcher.json")
}

// withToken fills the inbox's address and token from the session registry,
// which has the latest: a restarted session keeps its id under a new socket. A
// token an older record still holds serves only without it.
func (c *LauncherChannel) withToken() {
	if entry, ok := registeredLauncher(c.ClaudeSession, c.ClaudeSocket); ok {
		c.ClaudeSocket, c.ClaudeToken = entry.ClaudeSocket, entry.ClaudeToken
	}
}

// dropLauncherToken takes the token out of a finished job's record, where
// versions before v0.42.7 kept it. Everything else in the file stays.
func dropLauncherToken(job jobs.Job) error {
	path := launcherFile(job)
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	if _, held := fields["claude_token"]; !held {
		return nil
	}
	delete(fields, "claude_token")
	if data, err = json.Marshal(fields); err != nil {
		return err
	}
	return jobs.AtomicWriteFile(path, data, 0o600)
}

type TellReceipt struct {
	Parked       bool
	JobID        string
	Agent        string
	Status       jobs.Status
	AgentSession string
	jobs.MessageStats
	MessagingSource  string
	MessagingEnabled bool
	Warning          string
	// Asked is the id the caller gave when the message went to a later turn.
	Asked string
}

func (s *Service) Tell(ctx context.Context, raw JobRequest, from, text string) error {
	_, err := s.TellWithReceipt(ctx, raw, from, text)
	return err
}

func (s *Service) TellWithReceipt(ctx context.Context, raw JobRequest, from, text string) (TellReceipt, error) {
	return s.tellWithReceipt(ctx, raw, from, text, true)
}

var errTurnMoved = errors.New("the turn was resumed meanwhile")

// tellWithReceipt queues a message for the newest turn of the job named. A
// resume claims its turn under the lock the message is written under, so the
// message is either carried by the resume or goes to the turn after it.
func (s *Service) tellWithReceipt(ctx context.Context, raw JobRequest, from, text string, allowFinished bool) (TellReceipt, error) {
	req, err := s.normalizeJobRequest(ctx, raw)
	if err != nil {
		return TellReceipt{}, err
	}
	for {
		_, job, claim, err := newestTurn(ctx, jobs.JobRef{ID: req.JobID, CWD: req.CWD})
		var pending *claimPendingError
		if err != nil && !errors.As(err, &pending) {
			return TellReceipt{}, fmt.Errorf("load job %s: %w", req.JobID, err)
		}
		// A resume still to come carries what its turn's inbox holds.
		receipt, err := s.tellTurn(ctx, JobRequest{CWD: job.CWD, JobID: job.ID}, claim, from, text, allowFinished || pending != nil)
		if errors.Is(err, errTurnMoved) {
			continue
		}
		if job.ID != req.JobID {
			receipt.Asked = req.JobID
		}
		return receipt, err
	}
}

func (s *Service) tellTurn(ctx context.Context, raw JobRequest, reachedWith *jobs.ResumeClaim, from, text string, allowFinished bool) (receipt TellReceipt, err error) {
	req, err := s.normalizeJobRequest(ctx, raw)
	if err != nil {
		return receipt, err
	}
	if strings.TrimSpace(text) == "" {
		return receipt, errors.New("tell requires message text")
	}
	if from == "" {
		from = "launcher"
	}
	store := jobs.NewStore(req.CWD)
	err = jobs.Patiently(ctx, func() error {
		return store.WithJobLock(req.JobID, func() error {
			job, err := store.Load(req.JobID)
			if err != nil {
				return fmt.Errorf("load job %s: %w", req.JobID, err)
			}
			if claim, err := store.ReadResumeClaim(job.ID); err != nil {
				return err
			} else if !sameClaim(claim, reachedWith) {
				return errTurnMoved
			}
			session := strings.TrimSpace(job.Session())
			finished := jobs.IsTerminalStatus(job.Status)
			if finished {
				if !allowFinished {
					return fmt.Errorf("job %s is finished; use --resume %s to continue", job.ID, resumeHint(session))
				}
				if session == "" {
					return fmt.Errorf("message not queued: job %s is finished and recorded no agent session to resume", job.ID)
				}
			}
			mailbox, err := jobs.MailboxSnapshotLocked(ctx, store, job.ID)
			if err != nil {
				return err
			}
			support, err := store.MessagingSupport(job, mailbox)
			if err != nil {
				return err
			}
			if !finished && !support.Enabled && session == "" {
				return fmt.Errorf("message not queued: job %s has no messaging inbox and no agent session to --resume; wait for its session to be recorded and try again", job.ID)
			}
			now := time.Now().UTC()
			if err := store.AppendMessageLocked(job.ID, "inbox", jobs.Message{Time: now, From: from, Text: text}); err != nil {
				return err
			}
			stats := mailbox.StatsAt(now)
			if stats.InboxUnread == 0 || (stats.OldestUnreadAt != nil && now.Before(*stats.OldestUnreadAt)) {
				stats.OldestUnreadAt = &now
				stats.OldestUnreadAge = "0s"
			}
			stats.InboxUnread++
			if stats.LastMessageAt == nil || now.After(*stats.LastMessageAt) {
				stats.LastMessageAt = &now
			}
			receipt = TellReceipt{Parked: job.TurnEnd != nil && job.TurnEnd.Kind == jobs.TurnSuspended, JobID: job.ID, Agent: job.Spec.Agent, Status: job.Status, AgentSession: session, MessageStats: stats, MessagingEnabled: support.Enabled, MessagingSource: support.Source, Warning: support.Warning}
			return nil
		})
	})
	return receipt, err
}

func resumeHint(session string) string {
	if session == "" {
		return "<agent-session>"
	}
	return session
}

// labelPart cannot inject a header, a newline, or terminal escape sequences.
func labelPart(text string) string {
	return strings.Map(func(r rune) rune {
		if directionFormatting(r) {
			return -1
		}
		if bracketReplacement(r) != r || unicode.IsControl(r) || (unicode.IsSpace(r) && r != ' ') {
			return '_'
		}
		return r
	}, text)
}

func messageHeader(job jobs.Job) string {
	branch := job.Branch
	if branch == "" {
		branch = "unknown"
	}
	return fmt.Sprintf("⟦peer · %s job %s · %s@%s · reply: peeragent tell %s \"…\"⟧ ", labelPart(job.Spec.Agent), job.ID, labelPart(filepath.Base(job.CWD)), labelPart(branch), job.ID)
}

func agentMessageHeader(name string) string {
	clean := labelPart(name)
	return fmt.Sprintf("⟦agent · %s · reply: peeragent tell --as %s \"…\"⟧ ", clean, clean)
}

func directionFormatting(r rune) bool {
	return r == '\u200e' || r == '\u200f' || (r >= '\u202a' && r <= '\u202e') || (r >= '\u2066' && r <= '\u2069')
}

func bracketReplacement(r rune) rune {
	switch r {
	case '⟦', '〚', '⟬':
		return '['
	case '⟧', '〛', '⟭':
		return ']'
	}
	return r
}

func messageBody(text string) string {
	return strings.Map(func(r rune) rune {
		if directionFormatting(r) {
			return -1
		}
		if unicode.IsControl(r) || (unicode.IsSpace(r) && r != ' ') {
			return ' '
		}
		return bracketReplacement(r)
	}, text)
}

type SayReceipt struct {
	Status string
	Reason string
}

type AgentTellReceipt struct {
	Warning string
	Name    string
	jobs.MessageStats
}

func evaluateOutbox(outbox []jobs.Message, now time.Time, rawText, sanitizedText, dest, scopeLabel string) (dup SayReceipt, refusal string) {
	switch {
	case strings.TrimSpace(rawText) == "":
		return dup, "say requires message text"
	case utf8.RuneCountInString(rawText) > 2000:
		return dup, fmt.Sprintf("message exceeds 2,000 characters (got %d)", utf8.RuneCountInString(rawText))
	}
	var recent []time.Time
	for _, prior := range outbox {
		if !prior.Time.After(now.Add(-5 * time.Minute)) {
			continue
		}
		// A pending or failed write might already have reached the recipient.
		if prior.Text == sanitizedText && prior.To == dest && (prior.Status == "sent" || prior.Status == "pending" || prior.Status == "queued") {
			dup = SayReceipt{Status: prior.Status, Reason: "duplicate suppressed, " + prior.Reason}
			if prior.Status == "pending" {
				dup.Reason = "delivery already pending, duplicate suppressed"
			}
			return dup, ""
		}
		if prior.DeliveryAttempted {
			recent = append(recent, prior.Time)
		}
	}
	if len(recent) >= 3 {
		sort.Slice(recent, func(i, j int) bool { return recent[i].Before(recent[j]) })
		next := recent[len(recent)-3].Add(5 * time.Minute)
		return dup, fmt.Sprintf("rate limit: at most 3 messages per 5 minutes per %s; next send allowed at %s", scopeLabel, next.Format(time.RFC3339Nano))
	}
	return dup, ""
}

// Say records a pending reservation before writing to a native inbox outside the lock.
// Pending counts against the bound too: a killed sender may have delivered.
func (s *Service) Say(ctx context.Context, raw JobRequest, text string) (SayReceipt, error) {
	return s.SayTo(ctx, raw, "", text)
}

// SayTo delivers a peer job's message to its recorded launcher (when target is
// empty) or to a named Claude Code orchestrator from the private session registry.
func (s *Service) SayTo(ctx context.Context, raw JobRequest, target, text string) (receipt SayReceipt, err error) {
	req, err := s.normalizeJobRequest(ctx, raw)
	if err != nil {
		return receipt, err
	}
	store := jobs.NewStore(req.CWD)
	var job jobs.Job
	var channel LauncherChannel
	var targetSession *registeredSession
	targetMailbox := ""
	target = strings.TrimSpace(target)
	dest := target
	targetQueued, targetRefusal := "", ""

	if target != "" && strings.TrimSpace(text) != "" && utf8.RuneCountInString(text) <= 2000 {
		resolved, lookupErr := lookupRegisteredSession(ctx, target)
		switch {
		case lookupErr == nil:
			targetSession = &resolved
			dest = resolved.Name
			channel = LauncherChannel{
				ClaudeSocket:  resolved.ClaudeSocket,
				ClaudeToken:   resolved.ClaudeToken,
				ClaudeSession: resolved.SessionID,
			}
		case errors.Is(lookupErr, errSessionNotFound):
			if exists, err := jobs.AgentMailboxExists(target); err == nil && exists {
				targetMailbox = target
			} else {
				targetQueued = lookupErr.Error()
				if jobs.ValidateAgentName(target) == nil {
					targetQueued += "; to send to an agent mailbox instead, run peeragent tell --as " + target
				}
			}
		case errors.Is(lookupErr, errSessionAmbiguous):
			targetRefusal = lookupErr.Error()
		default:
			return receipt, fmt.Errorf("say: %w; use your handback instead", lookupErr)
		}
	}

	entry := jobs.Message{Time: time.Now().UTC(), To: dest, Text: messageBody(text), Status: "pending"}
	refusal, queued := "", ""
	err = jobs.Patiently(ctx, func() error {
		return store.WithJobLock(req.JobID, func() error {
			var err error
			job, err = store.Load(req.JobID)
			if err != nil {
				return fmt.Errorf("load job %s: %w", req.JobID, err)
			}
			entry.From = job.Spec.Agent
			mailbox, err := jobs.MailboxSnapshotLocked(ctx, store, job.ID)
			if err != nil {
				return err
			}
			entry.ID = fmt.Sprintf("%s-%d", job.ID, len(mailbox.Outbox)+1)
			var dup SayReceipt
			dup, refusal = evaluateOutbox(mailbox.Outbox, entry.Time, text, entry.Text, dest, "job")
			if dup.Status != "" {
				receipt = dup
				return nil
			}
			if refusal == "" {
				if target != "" {
					refusal = targetRefusal
					queued = targetQueued
				} else {
					data, err := os.ReadFile(launcherFile(job))
					if os.IsNotExist(err) {
						queued = "no recorded native launcher inbox"
					} else if err != nil {
						return fmt.Errorf("read launcher channel: %w", err)
					} else if err := json.Unmarshal(data, &channel); err != nil {
						return fmt.Errorf("decode launcher channel: %w", err)
					} else if channel.withToken(); channel.PeerJob == nil && (channel.ClaudeSocket == "" || channel.ClaudeToken == "") {
						queued = "launcher has no safe native inbox; terminal input delivery is disabled"
					}
				}
			}
			if refusal != "" {
				entry.Status = "refused"
				entry.Reason = refusal
			} else if queued != "" {
				entry.Status, entry.Reason = "queued", queued
			} else {
				entry.DeliveryAttempted = true
			}
			return store.AppendMessageLocked(job.ID, "outbox", entry)
		})
	})
	if err != nil {
		return receipt, fmt.Errorf("say: %w; use your handback instead", err)
	}
	if receipt.Status != "" {
		return receipt, nil
	}
	if refusal != "" {
		return receipt, fmt.Errorf("say: %s; use your handback instead", refusal)
	}
	if queued != "" {
		return SayReceipt{Status: "queued", Reason: queued}, nil
	}
	deliveryCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if targetMailbox != "" {
		if sent, err := s.TellAgentWithReceipt(deliveryCtx, targetMailbox, job.ID, messageHeader(job)+entry.Text); err != nil {
			entry.Status, entry.Reason = "queued", "agent mailbox delivery unavailable: "+err.Error()
		} else {
			entry.Status = "sent"
			entry.Reason = sent.Warning + fmt.Sprintf("delivered to agent %q mailbox; it reads replies with peeragent inbox --as %s", targetMailbox, targetMailbox)
		}
	} else if channel.PeerJob != nil {
		parent := channel.PeerJob
		reply, err := s.tellWithReceipt(deliveryCtx, JobRequest{CWD: parent.CWD, JobID: parent.JobID}, job.ID, messageHeader(job)+entry.Text, false)
		switch {
		case err != nil:
			entry.Status, entry.Reason = "queued", "launcher job inbox unavailable: "+err.Error()
		case !reply.MessagingEnabled:
			entry.Status, entry.Reason = "queued", "retained in launcher job inbox for its next --resume"
		default:
			entry.Status, entry.Reason = "sent", "submitted to launcher job inbox; it reads replies between long steps"
		}
	} else if err := deliverClaudeInbox(deliveryCtx, channel, messageHeader(job)+entry.Text); err != nil {
		entry.Status = "queued"
		entry.Reason = "native inbox delivery unconfirmed: " + err.Error()
		if targetSession != nil {
			dropSessionIfDead(ctx, *targetSession)
		}
	} else if targetSession != nil {
		entry.Status = "sent"
		entry.Reason = fmt.Sprintf("submitted to Claude Code session %q inbox; the protocol does not acknowledge acceptance", targetSession.Name)
	} else {
		entry.Status = "sent"
		entry.Reason = "submitted to Claude Code's inbox; the protocol does not acknowledge acceptance"
	}
	err = jobs.Patiently(ctx, func() error {
		return store.WithJobLock(job.ID, func() error { return store.AppendMessageLocked(job.ID, "outbox", entry) })
	})
	if err != nil {
		return receipt, fmt.Errorf("record say outcome: %w; use your handback instead", err)
	}
	return SayReceipt{Status: entry.Status, Reason: entry.Reason}, nil
}

// SayAs delivers a message from a standalone agent (--as NAME) to a registered
// Claude Code orchestrator (--to TARGET) with the same length, rate-limit,
// duplicate-suppression, and queued-on-failure guarantees as job say.
func (s *Service) SayAs(ctx context.Context, senderName, target, text string) (receipt SayReceipt, err error) {
	if err := jobs.ValidateAgentName(senderName); err != nil {
		return receipt, err
	}
	target = strings.TrimSpace(target)
	if target == "" {
		return receipt, errors.New("say --as requires --to <session>")
	}
	var targetSession *registeredSession
	var channel LauncherChannel
	targetMailbox := ""
	dest := target
	targetQueued, targetRefusal := "", ""

	if strings.TrimSpace(text) != "" && utf8.RuneCountInString(text) <= 2000 {
		resolved, lookupErr := lookupRegisteredSession(ctx, target)
		switch {
		case lookupErr == nil:
			targetSession = &resolved
			dest = resolved.Name
			channel = LauncherChannel{
				ClaudeSocket:  resolved.ClaudeSocket,
				ClaudeToken:   resolved.ClaudeToken,
				ClaudeSession: resolved.SessionID,
			}
		case errors.Is(lookupErr, errSessionNotFound):
			if exists, err := jobs.AgentMailboxExists(target); err == nil && exists {
				targetMailbox = target
			} else {
				targetQueued = lookupErr.Error()
				if jobs.ValidateAgentName(target) == nil {
					targetQueued += "; to send to an agent mailbox instead, run peeragent tell --as " + target
				}
			}
		case errors.Is(lookupErr, errSessionAmbiguous):
			targetRefusal = lookupErr.Error()
		default:
			return receipt, fmt.Errorf("say: %w", lookupErr)
		}
	}

	entry := jobs.Message{Time: time.Now().UTC(), From: senderName, To: dest, Text: messageBody(text), Status: "pending"}
	refusal, queued := "", ""
	err = jobs.WithAgentMailboxLock(senderName, func() error {
		mailbox, err := jobs.ReadAgentMailboxLocked(senderName)
		if err != nil {
			return err
		}
		entry.ID = fmt.Sprintf("%s-%d", senderName, len(mailbox.Outbox)+1)
		var dup SayReceipt
		dup, refusal = evaluateOutbox(mailbox.Outbox, entry.Time, text, entry.Text, dest, "sender")
		if dup.Status != "" {
			receipt = dup
			return nil
		}
		if refusal == "" {
			refusal = targetRefusal
			queued = targetQueued
		}
		if refusal != "" {
			entry.Status = "refused"
			entry.Reason = refusal
		} else if queued != "" {
			entry.Status, entry.Reason = "queued", queued
		} else {
			entry.DeliveryAttempted = true
		}
		return jobs.AppendAgentMessageLocked(senderName, "outbox", entry)
	})
	if err != nil {
		return receipt, fmt.Errorf("say: %w", err)
	}
	if receipt.Status != "" {
		return receipt, nil
	}
	if refusal != "" {
		return receipt, fmt.Errorf("say: %s", refusal)
	}
	if queued != "" {
		return SayReceipt{Status: "queued", Reason: queued}, nil
	}
	deliveryCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if targetMailbox != "" {
		if sent, err := s.TellAgentWithReceipt(deliveryCtx, targetMailbox, senderName, agentMessageHeader(senderName)+entry.Text); err != nil {
			entry.Status, entry.Reason = "queued", "agent mailbox delivery unavailable: "+err.Error()
		} else {
			entry.Status = "sent"
			entry.Reason = sent.Warning + fmt.Sprintf("delivered to agent %q mailbox; it reads replies with peeragent inbox --as %s", targetMailbox, targetMailbox)
		}
	} else if err := deliverClaudeInbox(deliveryCtx, channel, agentMessageHeader(senderName)+entry.Text); err != nil {
		entry.Status = "queued"
		entry.Reason = "native inbox delivery unconfirmed: " + err.Error()
		if targetSession != nil {
			dropSessionIfDead(ctx, *targetSession)
		}
	} else {
		entry.Status = "sent"
		entry.Reason = fmt.Sprintf("submitted to Claude Code session %q inbox; the protocol does not acknowledge acceptance", targetSession.Name)
	}
	err = jobs.WithAgentMailboxLock(senderName, func() error {
		return jobs.AppendAgentMessageLocked(senderName, "outbox", entry)
	})
	if err != nil {
		return receipt, fmt.Errorf("record say outcome: %w", err)
	}
	return SayReceipt{Status: entry.Status, Reason: entry.Reason}, nil
}

// TellAgentWithReceipt queues a reply in a standalone agent's per-name mailbox.
func (s *Service) TellAgentWithReceipt(ctx context.Context, name, from, text string) (receipt AgentTellReceipt, err error) {
	if err := jobs.ValidateAgentName(name); err != nil {
		return receipt, err
	}
	if strings.TrimSpace(text) == "" {
		return receipt, errors.New("tell requires message text")
	}
	if strings.TrimSpace(from) == "" {
		from = "launcher"
	}
	err = jobs.WithAgentMailboxLock(name, func() error {
		mailbox, err := jobs.ReadAgentMailboxLocked(name)
		if err != nil {
			return err
		}
		now := time.Now().UTC()
		if err := jobs.AppendAgentMessageLocked(name, "inbox", jobs.Message{Time: now, From: from, Text: text}); err != nil {
			return err
		}
		stats := mailbox.StatsAt(now)
		if stats.InboxUnread == 0 || (stats.OldestUnreadAt != nil && now.Before(*stats.OldestUnreadAt)) {
			stats.OldestUnreadAt = &now
			stats.OldestUnreadAge = "0s"
		}
		stats.InboxUnread++
		if stats.LastMessageAt == nil || now.After(*stats.LastMessageAt) {
			stats.LastMessageAt = &now
		}
		receipt = AgentTellReceipt{Name: name, MessageStats: stats}
		return nil
	})
	if err == nil && receipt.OldestUnreadAt != nil && time.Since(*receipt.OldestUnreadAt) >= 15*time.Minute {
		receipt.Warning = mailboxWarning(ctx, name, *receipt.OldestUnreadAt)
	}
	return receipt, err
}

// A mailbox name need not identify a session. Show live addresses without
// forwarding a private message on the strength of a similar name.
func mailboxWarning(ctx context.Context, name string, oldest time.Time) string {
	line := fmt.Sprintf("Nobody has read this box since %s (%s). ", oldest.Local().Format("15:04"), name)
	live, err := ListRegisteredSessions(ctx)
	if err != nil {
		return line + "Could not check live sessions. Run peeragent sessions.\n"
	}
	if len(live) == 0 {
		return line + "No live session is registered.\n"
	}
	// Prefer the exact name, then names sharing the mailbox's first word.
	word, _, _ := strings.Cut(strings.ToLower(name), "-")
	var matches, related, others []string
	for _, session := range live {
		target := session.SessionID
		if target == "" {
			target = fmt.Sprintf("%q", labelPart(session.Name))
		}
		choice := fmt.Sprintf("%s (%q)", labelPart(target), labelPart(session.Name))
		switch {
		case strings.EqualFold(session.Name, name) || session.SessionID == name:
			matches = append(matches, choice)
		case word != "" && strings.HasPrefix(strings.ToLower(session.Name), word):
			related = append(related, choice)
		default:
			others = append(others, choice)
		}
	}
	choices := matches
	if len(choices) == 0 {
		choices = related
	}
	if len(choices) == 0 {
		choices = others
	}
	if len(choices) > 3 {
		choices = append(choices[:3], "more in peeragent sessions")
	}
	return line + "Live destinations for peeragent say --to " + strings.Join(choices, ", ") + "\n"
}

// AgentMessages returns inbox and outbox history for a standalone agent without
// acknowledging unread replies.
func (s *Service) AgentMessages(_ context.Context, name string) ([]jobs.Message, error) {
	return jobs.AgentConversationHistory(name)
}

// TurnInbox reserves replies for one attempt so prompt delivery and an inbox
// command cannot deliver the same entry. Its durable outcome lets readers
// commit acceptance or recover unread replies after a worker crash.
type TurnInbox struct {
	Text    string
	batches []jobs.InboxSource
	owner   jobs.InboxSource
	attempt jobs.InboxAttempt
}

func PrepareTurnInbox(ctx context.Context, job jobs.Job) (carry TurnInbox, prepareErr error) {
	attempt, err := jobs.BeginInboxAttempt(job)
	if err != nil {
		return carry, err
	}
	carry = TurnInbox{owner: jobs.InboxSource{JobID: job.ID, CWD: job.CWD}, attempt: attempt}
	defer func() {
		if prepareErr != nil {
			prepareErr = errors.Join(prepareErr, carry.Acknowledge(executil.Result{}, prepareErr))
		}
	}()
	sources := append([]jobs.InboxSource{}, job.InboxSources...)
	sources = append(sources, jobs.InboxSource{JobID: job.ID, CWD: job.CWD})
	type incoming struct {
		id    string
		entry jobs.Message
	}
	var entries []incoming
	seen := map[string]bool{}
	for _, source := range sources {
		if seen[source.JobID] {
			continue
		}
		seen[source.JobID] = true
		carry.batches = append(carry.batches, source)
		messages, err := jobs.ReserveInbox(ctx, jobs.NewStore(source.CWD), source.JobID, attempt)
		if err != nil {
			return carry, fmt.Errorf("reserve resume inbox for %s: %w", source.JobID, err)
		}
		for _, entry := range messages {
			entries = append(entries, incoming{source.JobID, entry})
		}
	}
	sort.SliceStable(entries, func(i, j int) bool { return entries[i].entry.Time.Before(entries[j].entry.Time) })
	var text strings.Builder
	if len(entries) > 0 {
		text.WriteString("\n\nMessages from the orchestrator (reserved for this attempt):\n")
	}
	for _, item := range entries {
		fmt.Fprintf(&text, "[%s · %s · job %s] %s\n", item.entry.Time.Format(time.RFC3339Nano), item.entry.From, item.id, item.entry.Text)
	}
	carry.Text = text.String()
	return carry, nil
}

// A resumed job whose record folder was removed during its turn (its worktree
// removed) has no attempt or mailbox left to settle: that is not an error, so
// the worker goes on to keep the turn's result outside the folder.
func (c TurnInbox) Acknowledge(execution executil.Result, executionErr error) error {
	if c.attempt.ID == "" {
		return nil
	}
	if _, err := os.Stat(filepath.Dir(c.attempt.Path)); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	accepted := executionErr == nil && execution.TurnStarted && !execution.CapacityExhausted && !execution.UsageLimited && !execution.AuthRequired && !execution.Interrupted
	var ownerErr error
	if accepted {
		var owner jobs.Job
		owner, ownerErr = jobs.NewStore(c.owner.CWD).Load(c.owner.JobID)
		accepted = ownerErr == nil && owner.Status != jobs.StatusCancelled
	}
	outcome, err := jobs.FinishInboxAttempt(c.attempt, accepted)
	if err != nil {
		return errors.Join(ownerErr, err)
	}
	var settleErr error
	for _, source := range c.batches {
		err := jobs.NewStore(source.CWD).SettleInboxAttempt(source.JobID, c.attempt.ID, outcome)
		if errors.Is(err, jobs.ErrRecordRemoved) {
			// A source job's record went with its worktree, and its mailbox with it.
			err = nil
		}
		settleErr = errors.Join(settleErr, err)
	}
	return errors.Join(ownerErr, settleErr)
}

func addMessaging(ctx context.Context, res *result.Result, job jobs.Job, conversation bool) error {
	return addMessagingWithStore(ctx, res, jobs.NewStore(job.CWD), job, conversation)
}

func addMessagingWithStore(ctx context.Context, res *result.Result, store jobs.Store, job jobs.Job, conversation bool) error {
	m, err := jobs.MailboxSnapshot(ctx, store, job.ID)
	if err != nil {
		return fmt.Errorf("read job %s mailbox: %w", job.ID, err)
	}
	stats := m.Stats()
	res.Metadata.MessageStats = &stats
	res.InboxUnread = stats.InboxUnread
	res.OldestUnreadAge = ""
	if stats.InboxUnread > 0 {
		res.OldestUnreadAge = stats.UnreadAge()
		if res.Status != result.StatusRunning && !res.Metadata.IndexedOnly {
			res.Summary = result.UnreadSummary(job.ID, job.Session(), stats) + "\n" + res.Summary
		}
	}
	support, err := store.MessagingSupport(job, m)
	if err != nil {
		return err
	}
	res.Metadata.MessagingEnabled = support.Enabled
	res.Metadata.MessagingSource = support.Source
	res.Metadata.MessagingWarning = support.Warning
	if conversation {
		res.Conversation = m.Conversation()
	}
	return nil
}

// JobMessages reads history without acknowledging or recovering inbox cursors.
func (s *Service) JobMessages(ctx context.Context, raw JobRequest) (res result.Result, err error) {
	req, err := s.normalizeJobRequest(ctx, raw)
	if err != nil {
		return res, err
	}
	defer func() { res.Metadata.LookupWarning = req.LookupWarning }()
	job, err := loadJobRequest(&req)
	store := jobs.NewStore(req.CWD)
	if os.IsNotExist(err) {
		return archivedJobResult(req, err)
	}
	if err != nil {
		return res, fmt.Errorf("load job %s: %w", req.JobID, err)
	}
	res = jobStatusResult(req, job)
	res.Conversation, err = store.ConversationHistory(job.ID)
	return res, err
}
