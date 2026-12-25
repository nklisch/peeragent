package jobs

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Message is a mailbox entry. Outbound entries also record delivery/refusal;
// pending reserves a rate-limit slot while delivery runs outside the job lock.
type Message struct {
	ID                string    `json:"id,omitempty"`
	Time              time.Time `json:"time"`
	From              string    `json:"from"`
	To                string    `json:"to,omitempty"`
	Text              string    `json:"text"`
	Direction         string    `json:"direction,omitempty"`
	Status            string    `json:"status,omitempty"`
	DeliveryAttempted bool      `json:"delivery_attempted,omitempty"`
	Reason            string    `json:"reason,omitempty"`
}

type MessageStats struct {
	OldestUnreadAt  *time.Time `json:"oldest_unread_at,omitempty"`
	OldestUnreadAge string     `json:"oldest_unread_age,omitempty"`
	InboxUnread     int        `json:"inbox_unread"`
	OutboxSent      int        `json:"outbox_sent"`
	LastMessageAt   *time.Time `json:"last_message_at,omitempty"`
}

type Mailbox struct {
	Inbox  []Message
	Outbox []Message
	Read   int
	state  inboxState
	unread []int
}

func (m Mailbox) Stats() MessageStats {
	return m.StatsAt(time.Now().UTC())
}

func (m Mailbox) StatsAt(now time.Time) MessageStats {
	stats := MessageStats{InboxUnread: m.UnreadCount()}
	unknownTime := false
	for _, index := range m.unread {
		at := m.Inbox[index].Time
		if at.IsZero() {
			unknownTime = true
			continue
		}
		if stats.OldestUnreadAt == nil || at.Before(*stats.OldestUnreadAt) {
			stats.OldestUnreadAt = &at
		}
	}
	if unknownTime {
		stats.OldestUnreadAt = nil
	}
	if stats.OldestUnreadAt != nil {
		stats.OldestUnreadAge = unreadAge(now.Sub(*stats.OldestUnreadAt))
	} else if stats.InboxUnread > 0 {
		stats.OldestUnreadAge = "unknown"
	}
	for _, entries := range [][]Message{m.Inbox, m.Outbox} {
		for _, entry := range entries {
			if entry.Status == "sent" {
				stats.OutboxSent++
			}
			if stats.LastMessageAt == nil || entry.Time.After(*stats.LastMessageAt) {
				at := entry.Time
				stats.LastMessageAt = &at
			}
		}
	}
	return stats
}

func (m Mailbox) inboxEntryStatus(index int) string {
	if index < m.Read || m.state.Entries[index].Read {
		return "read"
	}
	if m.state.Entries[index].Attempt != nil {
		return "reserved"
	}
	return "unread"
}

func (m Mailbox) Conversation() []Message {
	entries := make([]Message, 0, len(m.Inbox)+len(m.Outbox))
	for i, entry := range m.Inbox {
		entry.Direction = "inbox"
		entry.Status = m.inboxEntryStatus(i)
		entries = append(entries, entry)
	}
	for _, entry := range m.Outbox {
		entry.Direction = "outbox"
		entries = append(entries, entry)
	}
	sort.SliceStable(entries, func(i, j int) bool { return entries[i].Time.Before(entries[j].Time) })
	return entries
}

// ReadMailboxLocked must be called under WithJobLock, including read-only
// snapshots, so readers never observe a partial append or a mismatched cursor.
func (s Store) ReadMailboxLocked(id string) (Mailbox, error) {
	m, err := s.readMessageFilesLocked(id)
	if err != nil {
		return m, err
	}
	m.state, err = s.readInboxStateLocked(id)
	if err != nil {
		return m, err
	}
	if m.state.Read > len(m.Inbox) {
		return m, fmt.Errorf("inbox cursor outside mailbox of %d", len(m.Inbox))
	}
	for index, entry := range m.state.Entries {
		if index < m.state.Read || index >= len(m.Inbox) || (!entry.Read && entry.Attempt == nil) || (entry.Read && entry.Attempt != nil) {
			return m, fmt.Errorf("invalid inbox entry state at %d", index)
		}
	}
	if err := s.recoverInboxLocked(id, &m.state); err != nil {
		return m, err
	}
	m.Read = m.state.Read
	for index := m.Read; index < len(m.Inbox); index++ {
		entry := m.state.Entries[index]
		if !entry.Read && entry.Attempt == nil {
			m.unread = append(m.unread, index)
		}
	}
	return m, nil
}

// ConversationHistory reports each inbox message's read/unread/reserved state
// without mutating, settling, or acknowledging inbox state on disk.
func (s Store) ConversationHistory(id string) ([]Message, error) {
	var entries []Message
	err := s.WithJobLock(id, func() error {
		m, err := s.readMessageFilesLocked(id)
		if err != nil {
			return err
		}
		state, err := s.readInboxStateLocked(id)
		if err != nil {
			return err
		}
		if _, err := resolveInboxState(&state); err != nil {
			return err
		}
		state.advanceRead()
		m.state = state
		m.Read = state.Read
		entries = m.Conversation()
		return nil
	})
	return entries, err
}

func (s Store) readMessageFilesLocked(id string) (Mailbox, error) {
	dir, err := s.jobDir(id)
	if err != nil {
		return Mailbox{}, err
	}
	return readMessageFilesFromDir(dir)
}

func readMessageFilesFromDir(dir string) (Mailbox, error) {
	var m Mailbox
	for _, file := range []struct {
		name    string
		entries *[]Message
	}{{"inbox.jsonl", &m.Inbox}, {"outbox.jsonl", &m.Outbox}} {
		data, err := os.ReadFile(filepath.Join(dir, file.name))
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return m, fmt.Errorf("read %s: %w", file.name, err)
		}
		positions := map[string]int{}
		for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
			if line == "" {
				continue
			}
			var entry Message
			if err := json.Unmarshal([]byte(line), &entry); err != nil {
				return m, fmt.Errorf("decode %s: %w", file.name, err)
			}
			if file.name == "outbox.jsonl" && entry.ID != "" {
				if position, found := positions[entry.ID]; found {
					(*file.entries)[position] = entry
					continue
				}
				positions[entry.ID] = len(*file.entries)
			}
			*file.entries = append(*file.entries, entry)
		}
	}
	return m, nil
}

func (m Mailbox) UnreadCount() int { return len(m.unread) }
func (m Mailbox) UnreadMessages() []Message {
	entries := make([]Message, 0, len(m.unread))
	for _, index := range m.unread {
		entries = append(entries, m.Inbox[index])
	}
	return entries
}

// Mailbox snapshots a known job. Callers resolve the job before this read.
func (s Store) Mailbox(id string) (Mailbox, error) {
	var m Mailbox
	err := s.WithJobLock(id, func() error {
		var err error
		m, err = s.ReadMailboxLocked(id)
		return err
	})
	return m, err
}

func (s Store) AppendMessageLocked(id, box string, entry Message) error {
	dir, err := s.jobDir(id)
	if err != nil {
		return err
	}
	return appendMessageToDir(dir, box, entry)
}

func appendMessageToDir(dir, box string, entry Message) error {
	data, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	file, err := os.OpenFile(filepath.Join(dir, box+".jsonl"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return fmt.Errorf("open %s: %w", box, err)
	}
	_, writeErr := file.Write(append(data, '\n'))
	closeErr := file.Close()
	if writeErr != nil {
		return fmt.Errorf("append %s: %w", box, writeErr)
	}
	return closeErr
}

// ReadInbox holds the same lock as tell through delivery and acknowledgement.
// A failed output leaves the cursor unchanged; a concurrent append is either
// delivered in this batch or stays unread for the next call.
func (s Store) ReadInbox(id string, deliver func([]Message) error) error {
	return s.ReadInboxContext(context.Background(), id, deliver)
}

func (s Store) ReadInboxContext(ctx context.Context, id string, deliver func([]Message) error) error {
	return Patiently(ctx, func() error {
		return s.WithJobLock(id, func() error {
			if _, err := s.Load(id); err != nil {
				return err
			}
			m, err := MailboxSnapshotLocked(ctx, s, id)
			if err != nil {
				return err
			}
			if err := deliver(m.UnreadMessages()); err != nil {
				return err
			}
			if len(m.unread) == 0 {
				return nil
			}
			for _, index := range m.unread {
				m.state.Entries[index] = inboxEntryState{Read: true}
			}
			m.state.advanceRead()
			return s.writeInboxStateLocked(id, m.state)
		})
	})
}

const InboxReadContext = "the job reads its inbox between long steps"

// FormatAge formats an elapsed duration in whole seconds below a minute and
// whole minutes at or above a minute, clamping negative values to 0s.
func FormatAge(age time.Duration) string {
	return unreadAge(age)
}

func unreadAge(age time.Duration) string {
	if age < 0 {
		age = 0
	}
	if age < time.Minute {
		return age.Truncate(time.Second).String()
	}
	return strings.TrimSuffix(age.Truncate(time.Minute).String(), "0s")
}

func (s MessageStats) UnreadAge() string {
	if s.OldestUnreadAge == "" {
		return "unknown"
	}
	return s.OldestUnreadAge
}

func (s MessageStats) UnreadSummary() string {
	text := fmt.Sprintf("unread %d", s.InboxUnread)
	if s.InboxUnread > 0 {
		text += fmt.Sprintf(", oldest %s", s.UnreadAge())
	}
	return text
}
