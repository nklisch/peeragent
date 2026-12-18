package jobs

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// CatalogRow is one job's indexed observation. Times are UTC nanoseconds; a
// nil time is unknown, never zero.
type CatalogRow struct {
	ID             string
	CWD            string
	Checkout       string
	Repo           string
	RecordDir      string
	Source         string
	Agent          string
	Session        string
	Account        string
	SessionAccount string
	CreatedAt      *time.Time
	LastEventAt    *time.Time
	FinishedAt     *time.Time
	IndexedAt      time.Time
	ObservedAt     *time.Time
	Status         Status
	Turn           string
	NextID         string
	// Claim is the suspended turn this job resumes (its resume_of).
	Claim         string
	Attempt       string
	Launcher      *ProcessIdentity
	Worker        *ProcessIdentity
	Revision      string
	Pending       bool
	ExpiresAt     *time.Time
	RecordUpdated *time.Time
	Payload       CatalogPayload
	// rawPayload keeps members this binary does not know, so a rewrite by an
	// older same-major binary preserves a newer minor's fields.
	rawPayload map[string]json.RawMessage
}

// CatalogPayload holds the listing fields that are not query keys. Each
// observation keeps its own age. Credentials, prompts, transcripts, reports
// and message bodies are never stored.
type CatalogPayload struct {
	Model         string        `json:"model,omitempty"`
	Effort        string        `json:"effort,omitempty"`
	Access        string        `json:"access,omitempty"`
	Summary       string        `json:"summary,omitempty"`
	FailureReason string        `json:"failure_reason,omitempty"`
	Failure       string        `json:"failure,omitempty"`
	ExitCode      int           `json:"exit_code,omitempty"`
	StopReason    string        `json:"stop_reason,omitempty"`
	StopMessage   string        `json:"stop_message,omitempty"`
	LastMessage   string        `json:"last_message,omitempty"`
	Messages      *MessageStats `json:"messages,omitempty"`
	MessagesAt    *time.Time    `json:"messages_at,omitempty"`
}

// compactSummaryLimit is the compact summary's rule; full display reads the
// job's own result.
const compactSummaryLimit = 600

func compactSummary(s string) string {
	if len(s) <= compactSummaryLimit {
		return s
	}
	text := []rune(s)
	if len(text) <= compactSummaryLimit {
		return s
	}
	return string(text[:compactSummaryLimit-1]) + "…"
}

const rowColumns = `id, cwd, checkout, repo, record_dir, source, agent, session, account, session_account,
 created_ns, last_event_ns, finished_ns, indexed_ns, observed_ns, status, turn, next_id, claim, attempt,
 launcher, worker, revision, pending, expires_ns, record_updated_ns, payload`

func nsOf(t *time.Time) any {
	if t == nil || t.IsZero() {
		return nil
	}
	return t.UTC().UnixNano()
}

func timeOf(v sql.NullInt64) *time.Time {
	if !v.Valid {
		return nil
	}
	t := time.Unix(0, v.Int64).UTC()
	return &t
}

func strOrNil(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func identityJSON(p *ProcessIdentity) any {
	if p == nil {
		return nil
	}
	data, _ := json.Marshal(p)
	return string(data)
}

func identityOf(v sql.NullString) *ProcessIdentity {
	if !v.Valid || v.String == "" {
		return nil
	}
	var p ProcessIdentity
	if json.Unmarshal([]byte(v.String), &p) != nil {
		return nil
	}
	return &p
}

type rowScanner interface{ Scan(...any) error }

func scanRow(sc rowScanner) (CatalogRow, error) {
	var r CatalogRow
	var checkout, repo, recordDir, agent, session, account, sessionAccount, turn, nextID, claim, attempt, launcher, worker, revision sql.NullString
	var created, lastEvent, finished, observed, expires, recordUpdated sql.NullInt64
	var indexed int64
	var pending int
	var status, payload string
	if err := sc.Scan(&r.ID, &r.CWD, &checkout, &repo, &recordDir, &r.Source, &agent, &session, &account, &sessionAccount,
		&created, &lastEvent, &finished, &indexed, &observed, &status, &turn, &nextID, &claim, &attempt,
		&launcher, &worker, &revision, &pending, &expires, &recordUpdated, &payload); err != nil {
		return r, err
	}
	r.Checkout, r.Repo, r.RecordDir = checkout.String, repo.String, recordDir.String
	r.Agent, r.Session, r.Account, r.SessionAccount = agent.String, session.String, account.String, sessionAccount.String
	r.CreatedAt, r.LastEventAt, r.FinishedAt = timeOf(created), timeOf(lastEvent), timeOf(finished)
	r.IndexedAt = time.Unix(0, indexed).UTC()
	r.ObservedAt, r.ExpiresAt, r.RecordUpdated = timeOf(observed), timeOf(expires), timeOf(recordUpdated)
	r.Status, r.Turn, r.NextID, r.Claim, r.Attempt = Status(status), turn.String, nextID.String, claim.String, attempt.String
	r.Launcher, r.Worker, r.Revision, r.Pending = identityOf(launcher), identityOf(worker), revision.String, pending != 0
	if payload != "" {
		if err := json.Unmarshal([]byte(payload), &r.rawPayload); err != nil {
			return r, fmt.Errorf("decode job %s payload: %w", r.ID, err)
		}
		if err := json.Unmarshal([]byte(payload), &r.Payload); err != nil {
			return r, fmt.Errorf("decode job %s payload: %w", r.ID, err)
		}
	}
	return r, nil
}

// encodePayload overlays the known members on the stored ones.
func (r CatalogRow) encodePayload() (string, error) {
	known, err := json.Marshal(r.Payload)
	if err != nil {
		return "", err
	}
	if len(r.rawPayload) == 0 {
		return string(known), nil
	}
	var mine map[string]json.RawMessage
	if err := json.Unmarshal(known, &mine); err != nil {
		return "", err
	}
	merged := make(map[string]json.RawMessage, len(r.rawPayload)+len(mine))
	for k, v := range r.rawPayload {
		if !knownPayloadMember[k] {
			merged[k] = v
		}
	}
	for k, v := range mine {
		merged[k] = v
	}
	data, err := json.Marshal(merged)
	return string(data), err
}

var knownPayloadMember = map[string]bool{"model": true, "effort": true, "access": true, "summary": true,
	"failure_reason": true, "failure": true, "exit_code": true, "stop_reason": true, "stop_message": true,
	"last_message": true, "messages": true, "messages_at": true}

func readRow(q interface {
	QueryRow(string, ...any) *sql.Row
}, id string) (CatalogRow, bool, error) {
	r, err := scanRow(q.QueryRow("SELECT "+rowColumns+" FROM jobs WHERE id = ?", id))
	if errors.Is(err, sql.ErrNoRows) {
		return CatalogRow{}, false, nil
	}
	return r, err == nil, err
}

// putRow writes every column of r; callers merge owned fields first.
func putRow(tx *sql.Tx, r CatalogRow) error {
	payload, err := r.encodePayload()
	if err != nil {
		return err
	}
	pending := 0
	if r.Pending {
		pending = 1
	}
	_, err = tx.Exec(`INSERT INTO jobs (`+rowColumns+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
 ON CONFLICT(id) DO UPDATE SET cwd=excluded.cwd, checkout=excluded.checkout, repo=excluded.repo,
 record_dir=excluded.record_dir, source=excluded.source, agent=excluded.agent, session=excluded.session,
 account=excluded.account, session_account=excluded.session_account, created_ns=excluded.created_ns,
 last_event_ns=excluded.last_event_ns, finished_ns=excluded.finished_ns, indexed_ns=excluded.indexed_ns,
 observed_ns=excluded.observed_ns, status=excluded.status, turn=excluded.turn, next_id=excluded.next_id,
 claim=excluded.claim, attempt=excluded.attempt, launcher=excluded.launcher, worker=excluded.worker,
 revision=excluded.revision, pending=excluded.pending, expires_ns=excluded.expires_ns,
 record_updated_ns=excluded.record_updated_ns, payload=excluded.payload`,
		r.ID, r.CWD, strOrNil(r.Checkout), strOrNil(r.Repo), strOrNil(r.RecordDir), r.Source,
		strOrNil(r.Agent), strOrNil(r.Session), strOrNil(r.Account), strOrNil(r.SessionAccount),
		nsOf(r.CreatedAt), nsOf(r.LastEventAt), nsOf(r.FinishedAt), r.IndexedAt.UTC().UnixNano(), nsOf(r.ObservedAt),
		string(r.Status), strOrNil(r.Turn), strOrNil(r.NextID), strOrNil(r.Claim), strOrNil(r.Attempt),
		identityJSON(r.Launcher), identityJSON(r.Worker), strOrNil(r.Revision), pending,
		nsOf(r.ExpiresAt), nsOf(r.RecordUpdated), payload)
	return err
}

// rowFromIndexed is the observation one legacy compact entry carries.
func rowFromIndexed(e IndexedJob, source string, now time.Time) CatalogRow {
	r := CatalogRow{ID: e.ID, CWD: e.CWD, Source: source, Agent: e.Agent, Session: e.AgentSession,
		Account: e.Account, SessionAccount: e.SessionAccount, Status: e.Status, Worker: e.Worker,
		IndexedAt: now, FinishedAt: e.FinishedAt,
		Payload: CatalogPayload{Model: e.Model, Effort: e.Effort, Access: e.Access, Summary: compactSummary(e.Summary),
			FailureReason: e.FailureReason, Failure: e.Failure, ExitCode: e.ExitCode, StopReason: e.StopReason, StopMessage: e.StopMessage}}
	if !e.StartedAt.IsZero() {
		t := e.StartedAt.UTC()
		r.CreatedAt = &t
	}
	r.Turn = e.Turn
	r.LastEventAt, r.Payload.LastMessage = e.LastEventAt, e.LastMessage
	if r.Status == "" {
		r.Status = Status("unknown")
	}
	r.applyExpiry()
	return r
}

// IndexedJob is the legacy compact view of a row.
func (r CatalogRow) IndexedJob() IndexedJob {
	e := IndexedJob{ID: r.ID, CWD: r.CWD, Agent: r.Agent, AgentSession: r.Session, Account: r.Account,
		SessionAccount: r.SessionAccount, Status: r.Status, Worker: r.Worker, FinishedAt: r.FinishedAt,
		Model: r.Payload.Model, Effort: r.Payload.Effort, Access: r.Payload.Access, Summary: r.Payload.Summary,
		FailureReason: r.Payload.FailureReason, Failure: r.Payload.Failure, ExitCode: r.Payload.ExitCode,
		StopReason: r.Payload.StopReason, StopMessage: r.Payload.StopMessage}
	if r.CreatedAt != nil {
		e.StartedAt = *r.CreatedAt
	}
	return e
}

// EndAt is the effective end time: finish, then last event, then creation.
func (r CatalogRow) EndAt() *time.Time {
	switch {
	case r.FinishedAt != nil:
		return r.FinishedAt
	case r.LastEventAt != nil:
		return r.LastEventAt
	default:
		return r.CreatedAt
	}
}

// applyExpiry sets the compact metadata's expiry from its last indexing, as
// the legacy entry's modification time set it.
func (r *CatalogRow) applyExpiry() {
	if r.Status == StatusRunning || r.Pending {
		r.ExpiresAt = nil
		return
	}
	t := r.IndexedAt.Add(resultRetention)
	r.ExpiresAt = &t
}

// mergeIndexed folds one publication of the legacy compact fields into the
// stored row: a late non-terminal save never replaces a terminal winner, and
// fields the publication does not carry stay as stored.
func mergeIndexed(prior CatalogRow, found bool, next CatalogRow) CatalogRow {
	if !found {
		return next
	}
	out := prior
	if IsTerminalStatus(prior.Status) && !IsTerminalStatus(next.Status) {
		next.Status, next.FinishedAt = prior.Status, prior.FinishedAt
		next.Payload.Summary, next.Payload.Failure, next.Payload.FailureReason = prior.Payload.Summary, prior.Payload.Failure, prior.Payload.FailureReason
		next.Payload.ExitCode, next.Payload.StopReason, next.Payload.StopMessage = prior.Payload.ExitCode, prior.Payload.StopReason, prior.Payload.StopMessage
	}
	out.CWD = next.CWD
	out.Status = next.Status
	out.IndexedAt = next.IndexedAt
	if next.Source != "" && (prior.Source == "" || prior.Source == "path" || next.Source == "record") {
		out.Source = next.Source
	}
	set := func(dst *string, v string) {
		if v != "" {
			*dst = v
		}
	}
	set(&out.Checkout, next.Checkout)
	set(&out.Repo, next.Repo)
	set(&out.RecordDir, next.RecordDir)
	set(&out.Agent, next.Agent)
	set(&out.Session, next.Session)
	set(&out.Account, next.Account)
	set(&out.SessionAccount, next.SessionAccount)
	if next.CreatedAt != nil && out.CreatedAt == nil {
		out.CreatedAt = next.CreatedAt
	}
	if next.FinishedAt != nil {
		out.FinishedAt = next.FinishedAt
	}
	if !IsTerminalStatus(out.Status) {
		out.FinishedAt = nil
	}
	if next.Worker != nil {
		out.Worker = next.Worker
	}
	if next.RecordUpdated != nil {
		out.RecordUpdated = next.RecordUpdated
	}
	if next.Turn != "" {
		out.Turn = next.Turn
	}
	if next.LastEventAt != nil && (out.LastEventAt == nil || next.LastEventAt.After(*out.LastEventAt)) {
		out.LastEventAt, out.Payload.LastMessage = next.LastEventAt, next.Payload.LastMessage
	}
	p := &out.Payload
	set(&p.Model, next.Payload.Model)
	set(&p.Effort, next.Payload.Effort)
	set(&p.Access, next.Payload.Access)
	if IsTerminalStatus(out.Status) {
		// A record-only publication (no result fields) keeps the terminal
		// details a result publication stored.
		if next.Payload.Summary != "" || next.Payload.StopReason != "" || next.Payload.Failure != "" {
			p.Summary, p.Failure, p.FailureReason = next.Payload.Summary, next.Payload.Failure, next.Payload.FailureReason
			p.ExitCode, p.StopReason, p.StopMessage = next.Payload.ExitCode, next.Payload.StopReason, next.Payload.StopMessage
		}
	}
	// A publication of the observed record clears a pending marker.
	out.Pending = next.Pending
	out.applyExpiry()
	return out
}

// scopeCache resolves a CWD's checkout and repository (Git common directory)
// once per process; publication fills both columns from it.
var scopeCache sync.Map

type cwdScope struct{ checkout, repo string }

func resolveScope(cwd string) cwdScope {
	if v, ok := scopeCache.Load(cwd); ok {
		return v.(cwdScope)
	}
	sc := cwdScope{checkout: filepath.Clean(cwd)}
	if checkout, ok := discoverGitCheckout(cwd); ok {
		if checkout.top != "" && filepath.IsAbs(checkout.top) {
			sc.checkout = filepath.Clean(checkout.top)
		}
		sc.repo = filepath.Clean(checkout.commonDir)
	}
	scopeCache.Store(cwd, sc)
	return sc
}

// recordDirFor is the physical record folder of a job in cwd, when it exists.
func recordDirFor(id, cwd string) string {
	store := NewStore(cwd)
	dir, err := store.jobDir(id)
	if err != nil {
		return ""
	}
	return dir
}

func ownedRecord(dir string) bool {
	root, err := recordsRoot()
	if err != nil || dir == "" {
		return false
	}
	rel, err := filepath.Rel(root, dir)
	return err == nil && filepath.IsLocal(rel) && !strings.HasPrefix(rel, "worktrees")
}
