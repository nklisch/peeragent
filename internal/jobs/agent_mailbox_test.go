package jobs

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"
)

func TestValidateAgentName(t *testing.T) {
	for _, good := range []string{"codex", "agy-1", "pi_glm", "Codex.Worktree", "a", "0agent"} {
		if err := ValidateAgentName(good); err != nil {
			t.Fatalf("rejected valid name %q: %v", good, err)
		}
	}
	for _, bad := range []string{"", " ", "-leading", ".hidden", "../escape", "a/b", "has space", "bad⟦name", string(make([]byte, 65))} {
		if err := ValidateAgentName(bad); !errors.Is(err, ErrInvalidAgentName) {
			t.Fatalf("expected ErrInvalidAgentName for %q, got %v", bad, err)
		}
	}
}

func TestAgentMailboxLockingReadFailureAndPermissions(t *testing.T) {
	t.Setenv("PEERAGENT_STATE_DIR", t.TempDir())

	// Reading an absent mailbox returns empty and creates no directory.
	called := false
	if err := ReadAgentInbox("fresh-agent", func(entries []Message) error {
		called = true
		if len(entries) != 0 {
			t.Fatalf("unexpected entries %#v", entries)
		}
		return nil
	}); err != nil || !called {
		t.Fatalf("absent read: called=%v err=%v", called, err)
	}
	dir, err := AgentMailboxDir("fresh-agent")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("absent read created directory: %v", err)
	}

	// Concurrent appends lose no messages.
	const total = 15
	var wg sync.WaitGroup
	errs := make(chan error, total)
	for i := 0; i < total; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			errs <- WithAgentMailboxLock("fresh-agent", func() error {
				return AppendAgentMessageLocked("fresh-agent", "inbox", Message{
					Time: time.Now().UTC(),
					From: "orchestrator",
					Text: "msg",
				})
			})
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}

	if runtime.GOOS != "windows" {
		if info, err := os.Stat(filepath.Dir(dir)); err != nil || info.Mode().Perm() != 0o700 {
			t.Fatalf("mailboxes root perm = %v (err %v)", info, err)
		}
		if info, err := os.Stat(dir); err != nil || info.Mode().Perm() != 0o700 {
			t.Fatalf("mailbox dir perm = %v (err %v)", info, err)
		}
		if info, err := os.Stat(filepath.Join(dir, "inbox.jsonl")); err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("inbox.jsonl perm = %v (err %v)", info, err)
		}
	}

	// Delivery failure leaves messages unread.
	deliverErr := errors.New("broken stdout")
	if err := ReadAgentInbox("fresh-agent", func(entries []Message) error {
		if len(entries) != total {
			t.Fatalf("got %d entries, want %d", len(entries), total)
		}
		return deliverErr
	}); !errors.Is(err, deliverErr) {
		t.Fatalf("expected deliverErr, got %v", err)
	}

	// Subsequent read still receives all messages and marks them read.
	var got []Message
	if err := ReadAgentInbox("fresh-agent", func(entries []Message) error {
		got = entries
		return nil
	}); err != nil || len(got) != total {
		t.Fatalf("second read got %d (err %v), want %d", len(got), err, total)
	}

	// Third read returns empty.
	got = nil
	if err := ReadAgentInbox("fresh-agent", func(entries []Message) error {
		got = entries
		return nil
	}); err != nil || len(got) != 0 {
		t.Fatalf("third read got %d (err %v), want 0", len(got), err)
	}
}
