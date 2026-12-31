//go:build linux

package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/nklisch/peeragent/internal/app"
	"github.com/nklisch/peeragent/internal/jobs"
)

// Several jobs wait in one process, on one heavy client. Each wakes in a
// service of its own when its own wait ends, also after that process was killed.
func TestWaitingFollowersShareOneProcessAndWakeInTheirOwn(t *testing.T) {
	if out, err := exec.Command("systemctl", "--user", "is-system-running").CombinedOutput(); err != nil {
		if state := strings.TrimSpace(string(out)); state != "running" && state != "degraded" {
			t.Skipf("systemd user manager unavailable (%s: %v)", state, err)
		}
	}
	root := t.TempDir()
	t.Setenv("PEERAGENT_STATE_DIR", filepath.Join(root, "state"))
	t.Setenv("HEAVYD_DASHBOARD", "http://127.0.0.1:1")
	t.Setenv("PEERAGENT_TEST_HELPER_MAIN", "1")
	t.Setenv("PEERAGENT_TEST_PARK_AFTER", "3s")
	t.Setenv("PEERAGENT_SCOPE", "best-effort")
	binDir := filepath.Join(root, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Like heavy: it answers for every handle once the first (or, with --all, each) has ended, or its time is up.
	heavy := `#!/bin/sh
shift; all=; longest=; handles=
while [ $# -gt 0 ]; do case $1 in --all) all=1;; --json) ;; --longest) longest=$2; shift;; *) handles="$handles $1";; esac; shift; done
case $longest in *[!0-9]*s|*m0s) echo "--longest needs a positive number of seconds, not '$longest'" >&2; exit 2;; esac
echo "$longest$handles" >> "` + root + `/heavy.log"
tries=0
while :; do
  ended=0; open=0; out=
  for h in $handles; do
    if [ -f "` + root + `/ended-$h" ]; then ended=1; state='"succeeded","verdict":"ended","exit":0'; else open=1; state='"running","verdict":"going"'; fi
    out="$out${out:+,}{\"handle\":\"$h\",\"job\":$h,\"job_id\":\"id$h\",\"state\":$state}"
  done
  if [ $open = 0 ] || [ $ended = 1 ] && [ -z "$all" ] || [ "$longest" = 1s ]; then break; fi
  tries=$((tries + 1)); [ $tries -lt 600 ] || break
  sleep 0.1
done
echo "{\"handles\":[$out]}"
`
	codex := `#!/bin/sh
set -eu
prompt=$(cat)
echo "{\"type\":\"thread.started\",\"thread_id\":\"session-$(basename "$PWD")\"}"
case " $* " in
  *" resume "*) printf 'Item: %s\ndone\n' "$PEERAGENT_OWN_NAME" > handoff.md; "` + os.Args[0] + `" finish --report "$PWD/handoff.md" >&2;;
  *) "` + os.Args[0] + `" park heavy:$(basename "$PWD") >&2;;
esac
echo '{"type":"item.completed","item":{"type":"agent_message","text":"turn over"}}'
`
	for name, script := range map[string]string{"heavy": heavy, "codex": codex} {
		if err := os.WriteFile(filepath.Join(binDir, name), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	handles := []string{"201", "202", "203"}
	ids := make(map[string]string)
	for _, handle := range handles {
		cwd := filepath.Join(root, handle)
		if err := os.Mkdir(cwd, 0o755); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(os.Args[0], "--async", "--agent", "codex", "--model", "astra", "--returns", "handoff", "--cwd", cwd, "--", "start work")
		cmd.Env = append(os.Environ(), "PEERAGENT_OWN_NAME=job-"+handle)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("launch: %v\n%s", err, out)
		}
		ids[handle] = decodeResult(t, out).Metadata.JobID
		unit := app.FollowerUnitName(ids[handle])
		t.Cleanup(func() { _ = exec.Command("systemctl", "--user", "stop", unit).Run() })
		cleanupAsyncJob(t, cwd, ids[handle])
	}

	active := func(unit string) bool {
		out, _ := exec.Command("systemctl", "--user", "is-active", unit).Output()
		state := strings.TrimSpace(string(out))
		return state == "active" || state == "activating"
	}
	// shared is the one process that follows every one of the jobs, or 0.
	shared := func(of ...string) (pid int, unit string) {
		for _, handle := range of {
			job, err := jobs.NewStore(filepath.Join(root, handle)).Load(ids[handle])
			if err != nil {
				return 0, ""
			}
			followers := jobs.FollowersIn(filepath.Dir(job.LogPath))
			if len(followers) != 1 || pid != 0 && followers[0].PID != pid || active(app.FollowerUnitName(ids[handle])) {
				return 0, ""
			}
			pid, unit = followers[0].PID, followers[0].Unit
		}
		return pid, unit
	}
	until := func(what string, done func() bool) {
		t.Helper()
		for deadline := time.Now().Add(60 * time.Second); !done(); time.Sleep(100 * time.Millisecond) {
			if time.Now().After(deadline) {
				said, _ := os.ReadFile(filepath.Join(root, "state", "followers", "shared.log"))
				t.Fatalf("never: %s\nshared follower:\n%s", what, said)
			}
		}
	}
	finished := func(handle string) bool {
		data, _ := os.ReadFile(filepath.Join(root, handle, "handoff.md"))
		if len(data) > 0 && !strings.Contains(string(data), "job-"+handle) {
			t.Fatalf("%s went on with another job's environment: %s", handle, data)
		}
		return len(data) > 0
	}
	end := func(handle string) {
		if err := os.WriteFile(filepath.Join(root, "ended-"+handle), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	var pid int
	var unit string
	until("three jobs followed by one process, their own services gone", func() bool {
		pid, unit = shared(handles...)
		return pid != 0
	})
	t.Cleanup(func() { _ = exec.Command("systemctl", "--user", "stop", unit).Run() })
	if unit == app.SharedFollowerUnit {
		t.Fatalf("the test's follower took the real one's name %s", unit)
	}
	until("one heavy client for the three", func() bool {
		log, _ := os.ReadFile(filepath.Join(root, "heavy.log"))
		return strings.Contains(string(log), "600s 201 202 203\n")
	})
	end("202")
	until("202 went on by itself", func() bool { return finished("202") })
	if finished("201") || finished("203") {
		t.Fatal("a job went on whose wait had not ended")
	}

	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	until("the others followed again after the shared process was killed", func() bool {
		next, _ := shared("201", "203")
		return next != 0 && next != pid
	})
	end("201")
	end("203")
	until("201 and 203 went on", func() bool { return finished("201") && finished("203") })
	for _, handle := range handles {
		if log, err := os.ReadFile(filepath.Join(root, "heavy.log")); err != nil || strings.Count(string(log), fmt.Sprintf(" %s\n", handle)) > 20 {
			t.Fatalf("heavy asked again and again (%v):\n%s", err, log)
		}
		until("the notes are gone", func() bool {
			_, err := os.Stat(filepath.Join(root, "state", "followers", ids[handle]+".json"))
			return os.IsNotExist(err)
		})
	}
}
