//go:build !windows

package app

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A restarted session keeps its id under a new socket and token: a job it
// launched before finds it. A slow or canceled probe never drops an entry.
func TestARestartedLauncherIsFound(t *testing.T) {
	t.Setenv("PEERAGENT_STATE_DIR", t.TempDir())
	dir, err := os.MkdirTemp("", "cc")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	socket := filepath.Join(dir, "new.sock")
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	for i, at := range []string{filepath.Join(dir, "old.sock"), socket} {
		if err := registerClaudeSession(registeredSession{Name: "night", SessionID: "s1", ClaudeSocket: at, ClaudeToken: []string{"old", "new"}[i], LastSeenAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	channel := LauncherChannel{ClaudeSocket: filepath.Join(dir, "old.sock"), ClaudeSession: "s1"}
	if channel.withToken(); channel.ClaudeSocket != socket || channel.ClaudeToken != "new" {
		t.Fatalf("channel %+v", channel)
	}
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if live, err := readLiveSessions(canceled); err != nil || len(live) != 1 {
		t.Fatalf("a canceled probe dropped the session: %d %v", len(live), err)
	}
	ln.Close()
	if live, err := readLiveSessions(t.Context()); err != nil || len(live) != 0 {
		t.Fatalf("a refused socket stayed: %d %v", len(live), err)
	}
}
