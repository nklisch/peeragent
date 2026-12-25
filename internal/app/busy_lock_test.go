package app

import (
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nklisch/peeragent/internal/jobs"
)

// holdLockMain is another process that holds the lock until its input ends.
func holdLockMain(path string) int {
	if jobs.WithFileLock(path, func() error {
		_, _ = os.Stdout.Write([]byte("."))
		_, _ = io.Copy(io.Discard, os.Stdin)
		return nil
	}) != nil {
		return 1
	}
	return 0
}

// A lock held far past the bounded wait, as by a process stalled on a loaded
// machine, ends no follower and loses no message or wait set.
func TestABusyJobLockIsWaitedOut(t *testing.T) {
	heavyDir := fakeHeavy(t)
	launcher := &finishingLauncher{}
	service := NewService(Options{Launcher: launcher, Executable: func() (string, error) { return "fake", nil }})
	cwd := t.TempDir()
	parked := suspendedTurn(t, service, cwd)
	if err := os.WriteFile(filepath.Join(heavyDir, "ended-123"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	holder := exec.Command(os.Args[0])
	holder.Env = append(os.Environ(), "PEERAGENT_TEST_HOLD_LOCK="+filepath.Join(filepath.Dir(parked.LogPath), "lock"))
	release, err := holder.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	ready, err := holder.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := holder.Start(); err != nil {
		t.Fatal(err)
	}
	if _, err := ready.Read(make([]byte, 1)); err != nil {
		t.Fatalf("the lock was not taken: %v", err)
	}
	var mu sync.Mutex
	var said []string
	followed, told := make(chan error, 1), make(chan error, 1)
	code := -1
	go func() {
		var err error
		_, code, err = service.Follow(t.Context(), WaitRequest{JobID: parked.ID, CWD: cwd, Say: func(line string) {
			mu.Lock()
			said = append(said, line)
			mu.Unlock()
		}})
		followed <- err
	}()
	go func() {
		told <- service.Tell(t.Context(), JobRequest{CWD: cwd, JobID: parked.ID}, "", "still here")
	}()
	time.Sleep(12 * time.Second) // more than twice the bounded wait
	select {
	case err := <-followed:
		t.Fatalf("the follower gave up: %v", err)
	case err := <-told:
		t.Fatalf("the message was given up on: %v", err)
	default:
	}
	release.Close()
	if err := holder.Wait(); err != nil {
		t.Fatal(err)
	}
	if err := <-told; err != nil {
		t.Fatal(err)
	}
	if err := <-followed; err != nil || code != WaitExitFinished || launcher.count() != 1 {
		t.Fatalf("follow %v exit %d, %d turns", err, code, launcher.count())
	}
	if text := strings.Join(said, "\n"); !strings.Contains(text, "still following job "+parked.ID) {
		t.Fatalf("said %s", text)
	}
}
