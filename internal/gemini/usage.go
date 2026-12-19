package gemini

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"time"
)

// UsageCommand is agy's slash command that reports the session's context and
// the account's quota. Sent as a prompt's only text, it answers in well under
// a second with one Markdown message and makes no model call.
const UsageCommand = "/usage"

// Usage is agy's answer to UsageCommand: its Markdown text, and the version
// of the agy that wrote it.
type Usage struct {
	Text    string
	Version string
}

// ReadUsage asks a running agy for its usage report.
type ReadUsage func(ctx context.Context) (Usage, error)

// UsageWaitError says agy refused a usage read for a while; Delay is the wait
// it named, zero when it named none.
type UsageWaitError struct {
	Delay time.Duration
}

func (e *UsageWaitError) Error() string {
	return "Antigravity asked to wait before reading usage again"
}

// usageLimits bound one usage read: the side session's opening and the
// command's answer.
var usageLimits = struct {
	open, answer time.Duration
}{
	open:   30 * time.Second,
	answer: 15 * time.Second,
}

// usageAsker reads UsageCommand on its own session of one agy: an ACP
// session runs one prompt at a time, and a command sent to a job's session
// while its turn runs waits for the turn to end (agy 1.6). A second session
// on the same agy answers at once while the job's turn goes on, and its text
// stays out of the job's conversation. The session is opened at the first
// read and kept for the agy's life; reads take turns.
type usageAsker struct {
	conn *acpConn
	cwd  string

	// ready is closed once initialize answered; version is what it said.
	ready     chan struct{}
	readyOnce sync.Once
	version   string

	// reading holds one read at a time.
	reading chan struct{}
	// session is the side session, once open.
	session string

	mu sync.Mutex
	// collecting is the session whose message chunks are kept, and text
	// what they said.
	collecting string
	text       strings.Builder
}

func newUsageAsker(cwd string) *usageAsker {
	return &usageAsker{cwd: cwd, ready: make(chan struct{}), reading: make(chan struct{}, 1)}
}

// initialized records the agy's version and lets reads begin.
func (u *usageAsker) initialized(version string) {
	u.readyOnce.Do(func() {
		u.version = version
		close(u.ready)
	})
}

// useSession makes session, already open with no turn running, the one reads
// go to: a probe's own session.
func (u *usageAsker) useSession(session string) {
	u.mu.Lock()
	u.session = session
	u.mu.Unlock()
}

// update keeps the read's message chunks, and reports whether params belong
// to a session this asker opened.
func (u *usageAsker) update(params json.RawMessage) bool {
	var update struct {
		SessionID string `json:"sessionId"`
		Update    struct {
			Kind    string          `json:"sessionUpdate"`
			Content json.RawMessage `json:"content"`
		} `json:"update"`
	}
	if json.Unmarshal(params, &update) != nil {
		return false
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if update.SessionID == "" || update.SessionID != u.session && update.SessionID != u.collecting {
		return false
	}
	if update.SessionID == u.collecting && update.Update.Kind == "agent_message_chunk" {
		var content struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if json.Unmarshal(update.Update.Content, &content) == nil && content.Type == "text" {
			u.text.WriteString(content.Text)
		}
	}
	return true
}

// read sends UsageCommand on the side session, opening it first.
func (u *usageAsker) read(ctx context.Context) (Usage, error) {
	select {
	case <-u.ready:
	case <-ctx.Done():
		return Usage{}, ctx.Err()
	case <-u.conn.gone:
		return Usage{}, errAgentGone
	}
	select {
	case u.reading <- struct{}{}:
		defer func() { <-u.reading }()
	case <-ctx.Done():
		return Usage{}, ctx.Err()
	}
	u.mu.Lock()
	session := u.session
	u.mu.Unlock()
	if session == "" {
		var opened sessionResult
		if err := u.conn.call(ctx, "session/new", map[string]any{"cwd": u.cwd, "mcpServers": []any{}}, &opened, usageLimits.open); err != nil {
			return Usage{}, usageError(err)
		}
		if opened.SessionID == "" {
			return Usage{}, errors.New("Antigravity opened no session for the usage read")
		}
		session = opened.SessionID
		u.useSession(session)
	}
	u.mu.Lock()
	u.collecting = session
	u.text.Reset()
	u.mu.Unlock()
	defer func() {
		u.mu.Lock()
		u.collecting = ""
		u.mu.Unlock()
	}()
	err := u.conn.call(ctx, "session/prompt", map[string]any{
		"sessionId": session,
		"prompt":    []any{map[string]any{"type": "text", "text": UsageCommand}},
	}, nil, usageLimits.answer)
	u.mu.Lock()
	text := u.text.String()
	u.mu.Unlock()
	if err != nil {
		return Usage{}, usageError(err)
	}
	// A refusal agy reports in the message, as it reports a turn's.
	if _, report := trailingReport(text, 0); strings.TrimSpace(report) != "" && !strings.Contains(text, "### Quota") {
		if outcome := classify(turnEvidence{ErrorReport: strings.TrimSpace(report), StopReason: "end_turn"}, time.Now()); outcome.Kind == KindBusy {
			return Usage{}, &UsageWaitError{Delay: outcome.RetryDelay}
		}
	}
	return Usage{Text: text, Version: u.version}, nil
}

// usageError turns a request's failure into a usage read's: a refusal for a
// while is a UsageWaitError.
func usageError(err error) error {
	var rerr *rpcError
	if errors.As(err, &rerr) {
		if outcome := classify(turnEvidence{RPCError: rerr}, time.Now()); outcome.Kind == KindBusy {
			return &UsageWaitError{Delay: outcome.RetryDelay}
		}
		return errors.New("Antigravity refused the usage read: " + safeText(rerr.Message))
	}
	return err
}
