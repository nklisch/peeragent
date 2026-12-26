package jobs

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

var agentNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// ErrInvalidAgentName identifies an --as mailbox name that cannot safely appear
// in headers, reply hints, or mailbox paths.
var ErrInvalidAgentName = errors.New("invalid agent name")

// ValidateAgentName checks a standalone agent's --as mailbox name.
func ValidateAgentName(name string) error {
	if !agentNamePattern.MatchString(name) {
		return fmt.Errorf("%w %q: use letters, digits, '.', '_' or '-' (1-64 characters, starting with a letter or digit)", ErrInvalidAgentName, name)
	}
	return nil
}

// AgentMailboxDir returns the private mailbox directory for a standalone agent.
func AgentMailboxDir(name string) (string, error) {
	return agentMailboxDir(name)
}

// AgentMailboxExists reports whether name is a valid standalone agent mailbox
// that somebody has already read or written.
func AgentMailboxExists(name string) (bool, error) {
	dir, err := agentMailboxDir(name)
	if err != nil {
		return false, nil
	}
	info, err := os.Stat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return info.IsDir(), nil
}

// TouchAgentMailbox creates the private mailbox directory for name so senders
// targeting that mailbox with `say --to` know somebody reads it.
func TouchAgentMailbox(name string) error {
	_, err := ensureAgentMailboxDir(name)
	return err
}

func agentMailboxDir(name string) (string, error) {
	if err := ValidateAgentName(name); err != nil {
		return "", err
	}
	root, err := stateRoot()
	if err != nil {
		return "", err
	}
	return filepath.Join(root, "mailboxes", sha256Hex(name)), nil
}

func ensureAgentMailboxDir(name string) (string, error) {
	dir, err := agentMailboxDir(name)
	if err != nil {
		return "", err
	}
	parent := filepath.Dir(dir)
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return "", err
	}
	_ = os.Chmod(parent, 0o700)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	_ = os.Chmod(dir, 0o700)
	return dir, nil
}

// WithAgentMailboxLock serializes reads and writes for a standalone agent's
// per-name mailbox, creating the private directory (mode 0700) if needed.
func WithAgentMailboxLock(name string, fn func() error) error {
	dir, err := ensureAgentMailboxDir(name)
	if err != nil {
		return err
	}
	return withFileLock(filepath.Join(dir, "lock"), fn)
}

// ReadAgentMailboxLocked reads a standalone agent's mailbox under
// WithAgentMailboxLock.
func ReadAgentMailboxLocked(name string) (Mailbox, error) {
	dir, err := agentMailboxDir(name)
	if err != nil {
		return Mailbox{}, err
	}
	return readAgentMailboxFromDir(dir)
}

func readAgentMailboxFromDir(dir string) (Mailbox, error) {
	m, err := readMessageFilesFromDir(dir)
	if err != nil {
		return m, err
	}
	state, err := readAgentInboxState(dir)
	if err != nil {
		return m, err
	}
	if state.Read > len(m.Inbox) {
		return m, fmt.Errorf("agent inbox cursor %d outside mailbox of %d", state.Read, len(m.Inbox))
	}
	m.state = state
	m.Read = state.Read
	for index := m.Read; index < len(m.Inbox); index++ {
		if !m.state.Entries[index].Read {
			m.unread = append(m.unread, index)
		}
	}
	return m, nil
}

func readAgentInboxState(dir string) (inboxState, error) {
	state := inboxState{Entries: map[int]inboxEntryState{}}
	data, err := os.ReadFile(filepath.Join(dir, "inbox-state.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return state, nil
	}
	if err != nil {
		return state, fmt.Errorf("read agent inbox state: %w", err)
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return state, nil
	}
	if err := json.Unmarshal(data, &state); err != nil {
		return state, fmt.Errorf("decode agent inbox state: %w", err)
	}
	if state.Entries == nil {
		state.Entries = map[int]inboxEntryState{}
	}
	if state.Read < 0 {
		return state, fmt.Errorf("negative agent inbox read cursor")
	}
	return state, nil
}

func writeAgentInboxState(dir string, state inboxState) error {
	data, err := json.Marshal(state)
	if err != nil {
		return err
	}
	return AtomicWriteFile(filepath.Join(dir, "inbox-state.json"), append(data, '\n'), 0o600)
}

// AppendAgentMessageLocked appends an entry to a standalone agent's inbox or
// outbox (mode 0600) under WithAgentMailboxLock.
func AppendAgentMessageLocked(name, box string, entry Message) error {
	dir, err := ensureAgentMailboxDir(name)
	if err != nil {
		return err
	}
	return appendMessageToDir(dir, box, entry)
}

// AgentMailbox snapshots a standalone agent's mailbox without creating files
// when no mailbox exists yet.
func AgentMailbox(name string) (Mailbox, error) {
	dir, err := agentMailboxDir(name)
	if err != nil {
		return Mailbox{}, err
	}
	if _, err := os.Stat(dir); errors.Is(err, fs.ErrNotExist) {
		return Mailbox{}, nil
	}
	var m Mailbox
	err = withFileLock(filepath.Join(dir, "lock"), func() error {
		var err error
		m, err = readAgentMailboxFromDir(dir)
		return err
	})
	return m, err
}

// ReadAgentInbox delivers unread replies from a standalone agent's per-name
// mailbox and advances the read cursor only after deliver succeeds.
func ReadAgentInbox(name string, deliver func([]Message) error) error {
	dir, err := agentMailboxDir(name)
	if err != nil {
		return err
	}
	if _, err := os.Stat(dir); errors.Is(err, fs.ErrNotExist) {
		return deliver(nil)
	}
	return withFileLock(filepath.Join(dir, "lock"), func() error {
		m, err := readAgentMailboxFromDir(dir)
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
		return writeAgentInboxState(dir, m.state)
	})
}

// AgentConversationHistory returns inbox and outbox entries for a standalone
// agent without acknowledging unread messages.
func AgentConversationHistory(name string) ([]Message, error) {
	m, err := AgentMailbox(name)
	if err != nil {
		return nil, err
	}
	return m.Conversation(), nil
}
