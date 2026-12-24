package main

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/nklisch/peeragent/internal/result"
	"github.com/nklisch/peeragent/internal/testsupport/fakeagy"
)

// busyFor holds the pool's lock as a live process other than the job's for
// longer than a command waits.
func busyFor(t *testing.T, root string) (released func() time.Time) {
	t.Helper()
	lock := filepath.Join(root, "pool.lock")
	if err := os.WriteFile(lock, []byte(fmt.Sprintf(`{"pid":%d}`, os.Getpid())), 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan time.Time, 1)
	go func() {
		time.Sleep(8 * time.Second)
		done <- time.Now()
		_ = os.Remove(lock)
	}()
	return func() time.Time { return <-done }
}

func TestALaunchWaitsOutABusyPool(t *testing.T) {
	check := func(t *testing.T, root string, launch func() result.Result) {
		t.Helper()
		released := busyFor(t, root)
		res := launch()
		ended := time.Now()
		if res.Status != result.StatusSuccess {
			t.Fatalf("%s: %s", res.Status, res.Summary)
		}
		if ended.Before(released()) {
			t.Fatal("the job ran while the pool was held, so this shows nothing")
		}
	}
	t.Run("codex", func(t *testing.T) {
		cwd, _, store := codexPoolEnv(t)
		codexPoolCLI(t, "add", "a")
		var session string
		check(t, store.Root, func() result.Result {
			res := cliResult(t, cwd, "--agent", "codex", "--model", "luna", "start")
			session = res.Metadata.AgentSession
			return res
		})
		check(t, store.Root, func() result.Result {
			return cliResult(t, cwd, "--agent", "codex", "--model", "luna", "--resume", session, "go on")
		})
	})
	t.Run("gemini", func(t *testing.T) {
		cwd, _, store := poolEnvironment(t, fakeagy.Script{SessionID: "sess-a", Reply: "done"}, "a")
		check(t, store.Root, func() result.Result { return geminiJob(t, cwd, "start") })
		check(t, store.Root, func() result.Result { return geminiJob(t, cwd, "--resume", "sess-a", "go on") })
	})
}
