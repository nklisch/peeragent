//go:build linux

package app

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/nklisch/peeragent/internal/executil"
	"github.com/nklisch/peeragent/internal/input"
	"github.com/nklisch/peeragent/internal/jobs"
	"github.com/nklisch/peeragent/internal/result"
)

func requireLinuxSystemd(t *testing.T) {
	t.Helper()
	for _, tool := range []string{"systemd-run", "systemctl", "busctl"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s unavailable", tool)
		}
	}
	if os.Getenv("DBUS_SESSION_BUS_ADDRESS") == "" {
		dir := os.Getenv("XDG_RUNTIME_DIR")
		if dir == "" {
			t.Skip("no systemd user bus")
		}
		if _, err := os.Stat(filepath.Join(dir, "bus")); err != nil {
			t.Skip("no systemd user bus")
		}
	}
}

func newAppTestSlice(t *testing.T) string {
	t.Helper()
	slice := fmt.Sprintf("peeragentapptest%d%s.slice", os.Getpid(), strings.ToLower(rand.Text())[:6])
	if out, err := exec.Command("systemctl", "--user", "set-property", "--runtime", slice, "MemoryAccounting=yes", "MemoryMax=512M", "MemorySwapMax=0").CombinedOutput(); err != nil {
		t.Fatalf("configure test slice %s: %v %s", slice, err, out)
	}
	t.Cleanup(func() {
		_ = exec.Command("systemctl", "--user", "stop", slice).Run()
		dropin := filepath.Join(fmt.Sprintf("/run/user/%d/systemd/user.control", os.Getuid()), slice+".d")
		_ = os.RemoveAll(dropin)
		_ = exec.Command("systemctl", "--user", "daemon-reload").Run()
	})
	return slice
}

// P1 proof 2: inside one scoped turn, a stray tool, a stand-in detached client
// that moves itself to heavyclients.slice, and a child job's worker (moved to
// peerworkers.slice by ProcessLauncher) start. When the turn ends, the stray
// tool dies while the detached client and the child worker live.
func TestTurnEndStopsStrayToolWhileDetachedClientAndChildWorkerSurvive(t *testing.T) {
	requireLinuxSystemd(t)
	t.Setenv("PEERAGENT_STATE_DIR", t.TempDir())
	slice := newAppTestSlice(t)
	tmp := t.TempDir()

	strayPIDFile := filepath.Join(tmp, "stray.pid")
	clientPIDFile := filepath.Join(tmp, "client.pid")
	clientUnit := fmt.Sprintf("heavy-client-test-%d-%s.scope", os.Getpid(), strings.ToLower(rand.Text())[:6])
	t.Cleanup(func() {
		_ = exec.Command("systemctl", "--user", "stop", clientUnit).Run()
	})

	// Launch a child worker via ProcessLauncher from inside a real turn scope
	// by verifying ProcessLauncher moves its child out of the turn's scope into
	// peerworkers.slice.
	childCWD := t.TempDir()
	childStore := jobs.NewStore(childCWD)
	childJob, err := childStore.Create(childCWD, jobs.ExecSpec{Agent: "codex", Model: "astra"}, "child")
	if err != nil {
		t.Fatal(err)
	}
	var childWorker *processWorker
	childUnit := "peeragent-worker-" + childJob.ID + ".scope"
	t.Cleanup(func() {
		if childWorker != nil && childWorker.cmd != nil && childWorker.cmd.Process != nil {
			_ = childWorker.cmd.Process.Kill()
			_, _ = childWorker.Wait()
		}
		_ = exec.Command("systemctl", "--user", "stop", childUnit).Run()
	})

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	ctx, finish, err := executil.WithMemoryGuard(ctx, executil.MemoryGuardOptions{
		JobID: "whatleaves" + strconv.Itoa(os.Getpid()),
		Slice: slice,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Start a scoped turn that spawns:
	// 1. a stray setsid tool (stays in the turn scope)
	// 2. a stand-in detached client that moves itself to heavyclients.slice
	script := fmt.Sprintf(`
setsid sleep 600 </dev/null >/dev/null 2>&1 &
echo $! > %q
setsid sleep 600 </dev/null >/dev/null 2>&1 &
client_pid=$!
echo "$client_pid" > %q
busctl --user call org.freedesktop.systemd1 /org/freedesktop/systemd1 org.freedesktop.systemd1.Manager StartTransientUnit 'ssa(sv)a(sa(sv))' %q replace 4 Description s 'Test detached client' Slice s heavyclients.slice CollectMode s inactive-or-failed PIDs au 1 "$client_pid" 0 >/dev/null
for i in $(seq 1 100); do
  if grep -q %q "/proc/$client_pid/cgroup" 2>/dev/null; then
    break
  fi
  sleep 0.01
done
exit 0
`, strayPIDFile, clientPIDFile, clientUnit, "/heavyclients.slice/"+clientUnit)

	// Also launch a child job worker through ProcessLauncher.start so it moves
	// into peerworkers.slice before the turn ends.
	launcher := ProcessLauncher{
		command: func(_ string, _ ...string) *exec.Cmd {
			return exec.Command("sleep", "600")
		},
	}
	childWorker, err = launcher.start("unused", childJob)
	if err != nil {
		t.Fatalf("ProcessLauncher.start child: %v", err)
	}
	childCG, err := os.ReadFile(fmt.Sprintf("/proc/%d/cgroup", childWorker.cmd.Process.Pid))
	if err != nil || !strings.Contains(string(childCG), "/peerworkers.slice/"+childUnit) {
		t.Fatalf("child worker cgroup = %q (err=%v), want /peerworkers.slice/%s", string(childCG), err, childUnit)
	}

	r, err := (executil.OSRunner{}).Run(ctx, "/bin/sh", []string{"-c", script}, "", "")
	finish(&r)
	if err != nil || r.ExitCode != 0 {
		t.Fatalf("turn Run = %+v err=%v", r, err)
	}

	readPID := func(p string) int {
		raw, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		n, err := strconv.Atoi(strings.TrimSpace(string(raw)))
		if err != nil || n <= 1 {
			t.Fatalf("bad pid in %s: %q", p, string(raw))
		}
		return n
	}
	strayPID := readPID(strayPIDFile)
	clientPID := readPID(clientPIDFile)
	t.Cleanup(func() {
		_ = syscall.Kill(strayPID, syscall.SIGKILL)
		_ = syscall.Kill(clientPID, syscall.SIGKILL)
	})

	if syscall.Kill(strayPID, 0) == nil {
		t.Fatalf("stray tool pid %d survived turn end", strayPID)
	}
	if err := syscall.Kill(clientPID, 0); err != nil {
		t.Fatalf("detached client pid %d died at turn end: %v", clientPID, err)
	}
	if err := syscall.Kill(childWorker.cmd.Process.Pid, 0); err != nil {
		t.Fatalf("child worker pid %d died at turn end: %v", childWorker.cmd.Process.Pid, err)
	}
}

// P1 proof 3: killing the worker and then cancelling (or reconciling) the job
// stops its recorded scope; a job with no recorded scope cancels as today.
func TestCancelAndReconcileStopRecordedScopeAfterWorkerDied(t *testing.T) {
	requireLinuxSystemd(t)
	slice := newAppTestSlice(t)

	startThrowawayScope := func(t *testing.T, unit string) int {
		t.Helper()
		pidFile := filepath.Join(t.TempDir(), "target.pid")
		t.Cleanup(func() {
			_ = executil.StopScope(unit)
		})
		cmd := exec.Command("systemd-run", "--user", "--scope", "--slice="+slice, "--unit="+unit, "--quiet",
			"-p", "OOMPolicy=continue", "-p", "TimeoutStopSec=5s", "--",
			"/bin/sh", "-c", fmt.Sprintf(`setsid sleep 600 </dev/null >/dev/null 2>&1 & echo $! > %q; wait`, pidFile))
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		})
		var pid int
		for i := 0; i < 100; i++ {
			if raw, err := os.ReadFile(pidFile); err == nil {
				if n, err := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil && n > 1 {
					pid = n
					break
				}
			}
			time.Sleep(20 * time.Millisecond)
		}
		if pid <= 1 {
			t.Fatalf("target sleep never wrote pid for scope %s", unit)
		}
		t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
		return pid
	}

	t.Run("cancel after worker died stops recorded scope", func(t *testing.T) {
		t.Setenv("PEERAGENT_STATE_DIR", t.TempDir())
		cwd := t.TempDir()
		store := jobs.NewStore(cwd)
		job, err := store.Create(cwd, jobs.ExecSpec{Agent: "codex", Model: "astra"}, "work")
		if err != nil {
			t.Fatal(err)
		}
		deadPID := exitedProcess(t)
		deadID := jobs.IdentifyProcess(deadPID)
		unit := "peeragent-" + job.ID + "-1.scope"
		targetPID := startThrowawayScope(t, unit)
		job.Worker = &deadID
		job.Scope = unit
		if err := store.Save(job); err != nil {
			t.Fatal(err)
		}

		res, err := NewService(Options{}).CancelJob(t.Context(), JobRequest{CWD: cwd, JobID: job.ID})
		if err != nil || res.Status != result.StatusCancelled {
			t.Fatalf("CancelJob = %+v err=%v", res, err)
		}
		if syscall.Kill(targetPID, 0) == nil {
			t.Fatalf("scope %s target pid %d survived CancelJob after dead worker", unit, targetPID)
		}
	})

	t.Run("reconcileWorker stops recorded scope when sealing dead worker", func(t *testing.T) {
		t.Setenv("PEERAGENT_STATE_DIR", t.TempDir())
		cwd := t.TempDir()
		store := jobs.NewStore(cwd)
		job, err := store.Create(cwd, jobs.ExecSpec{Agent: "codex", Model: "astra"}, "work")
		if err != nil {
			t.Fatal(err)
		}
		deadPID := exitedProcess(t)
		deadID := jobs.IdentifyProcess(deadPID)
		unit := "peeragent-" + job.ID + "-1.scope"
		targetPID := startThrowawayScope(t, unit)
		job.Worker = &deadID
		job.Scope = unit
		if err := store.Save(job); err != nil {
			t.Fatal(err)
		}

		settled, err := reconcileWorker(store, job)
		if err != nil || settled.Status != jobs.StatusInterrupted {
			t.Fatalf("reconcileWorker = %+v err=%v", settled, err)
		}
		if syscall.Kill(targetPID, 0) == nil {
			t.Fatalf("scope %s target pid %d survived reconcileWorker", unit, targetPID)
		}
	})

	t.Run("control cancel with no recorded scope works as today", func(t *testing.T) {
		t.Setenv("PEERAGENT_STATE_DIR", t.TempDir())
		cwd := t.TempDir()
		store := jobs.NewStore(cwd)
		job, err := store.Create(cwd, jobs.ExecSpec{Agent: "codex", Model: "astra"}, "work")
		if err != nil {
			t.Fatal(err)
		}
		res, err := NewService(Options{}).CancelJob(t.Context(), JobRequest{CWD: cwd, JobID: job.ID})
		if err != nil || res.Status != result.StatusCancelled {
			t.Fatalf("CancelJob without scope = %+v err=%v", res, err)
		}
	})
}

// P1 launcher refusal sites: failed moveWorker inside peeragent.slice stops
// the worker and fails as scope_unavailable (ordinary launch sealed failed;
// resumed turn unsealed and claim kept unfailed for next follower); outside
// peeragent.slice the worker stays unmoved and job.json says so.
func TestWorkerMoveFailureRefusalAndOutsideNote(t *testing.T) {
	t.Run("inside peeragent.slice refuses ordinary launch with scope_unavailable", func(t *testing.T) {
		t.Setenv("PEERAGENT_STATE_DIR", t.TempDir())
		t.Setenv(executil.ScopeEnvVar, "required")
		cwd := t.TempDir()
		var startedPID int
		launcher := ProcessLauncher{
			command: func(_ string, _ ...string) *exec.Cmd {
				return exec.Command("sleep", "60")
			},
			moveWorker: func(pid int, _ string) (bool, error) {
				startedPID = pid
				return false, fmt.Errorf("%w: busctl failed", executil.ErrScopeUnavailable)
			},
			inPeerSlice: func() bool { return true },
		}
		svc := NewService(Options{
			Launcher:   launcher,
			Executable: func() (string, error) { return "fake", nil },
		})
		res, err := svc.Launch(t.Context(), input.Delegation{
			Agent: "codex", Model: "gpt-6.3-astra", Effort: "high", CWD: cwd, TaskText: "work",
		})
		if !errors.Is(err, executil.ErrScopeUnavailable) || res.Failure != executil.FailureScopeUnavailable {
			t.Fatalf("expected scope_unavailable, got res=%+v err=%v", res, err)
		}
		if startedPID > 1 && syscall.Kill(startedPID, 0) == nil {
			_ = syscall.Kill(startedPID, syscall.SIGKILL)
			t.Fatalf("worker pid %d was not stopped on refused move", startedPID)
		}
		stored, err := svc.JobResult(t.Context(), JobRequest{CWD: cwd, JobID: res.Metadata.JobID})
		if err != nil || stored.Status != result.StatusFailed || stored.Failure != executil.FailureScopeUnavailable || stored.Metadata.StopReason != executil.FailureScopeUnavailable {
			t.Fatalf("sealed result = %+v err=%v", stored, err)
		}
	})

	t.Run("outside peeragent.slice keeps worker and records WorkerScopeNote", func(t *testing.T) {
		t.Setenv("PEERAGENT_STATE_DIR", t.TempDir())
		t.Setenv(executil.ScopeEnvVar, "required")
		cwd := t.TempDir()
		var workerCmd *exec.Cmd
		launcher := ProcessLauncher{
			command: func(_ string, _ ...string) *exec.Cmd {
				workerCmd = exec.Command("sleep", "60")
				return workerCmd
			},
			moveWorker: func(_ int, _ string) (bool, error) {
				return false, fmt.Errorf("%w: busctl unavailable", executil.ErrScopeUnavailable)
			},
			inPeerSlice: func() bool { return false },
		}
		t.Cleanup(func() {
			if workerCmd != nil && workerCmd.Process != nil {
				_ = workerCmd.Process.Kill()
				_ = workerCmd.Wait()
			}
		})
		svc := NewService(Options{
			Launcher:   launcher,
			Executable: func() (string, error) { return "fake", nil },
		})
		res, err := svc.Launch(t.Context(), input.Delegation{
			Agent: "codex", Model: "gpt-6.3-astra", Effort: "high", CWD: cwd, TaskText: "work",
		})
		if err != nil || res.Status != result.StatusRunning {
			t.Fatalf("outside peeragent.slice launch failed: res=%+v err=%v", res, err)
		}
		job, err := jobs.NewStore(cwd).Load(res.Metadata.JobID)
		if err != nil || !strings.Contains(job.WorkerScopeNote, "unmoved") {
			t.Fatalf("expected unmoved note in job.json, got %+v err=%v", job, err)
		}
	})

	t.Run("resumed turn failed move leaves job unsealed and claim unfailed", func(t *testing.T) {
		fakeHeavy(t)
		t.Setenv("PEERAGENT_STATE_DIR", t.TempDir())
		cwd := t.TempDir()
		svc := NewService(Options{
			Launcher: mailboxLauncher{start: func(job jobs.Job) error {
				return fmt.Errorf("%w: move worker failed", executil.ErrScopeUnavailable)
			}},
			Executable: func() (string, error) { return "fake", nil },
		})
		parked := suspendedTurn(t, svc, cwd)
		store := jobs.NewStore(cwd)

		_, err := svc.resumeTurn(t.Context(), store, parked, parked.Session(), cwd, false, "continue")
		if !errors.Is(err, executil.ErrScopeUnavailable) {
			t.Fatalf("expected ErrScopeUnavailable, got %v", err)
		}
		claim, err := store.ReadResumeClaim(parked.ID)
		if err != nil || claim == nil || claim.Failed != "" || claim.Claimer != nil {
			t.Fatalf("claim should stay unfailed on unstarted job for next follower: %+v err=%v", claim, err)
		}
		child, err := store.Load(claim.Job)
		if err != nil || child.Status != jobs.StatusRunning {
			t.Fatalf("resumed job should stay unsealed: %+v err=%v", child, err)
		}
	})
}

func TestJobOOMInboxNoticeAppendsLine(t *testing.T) {
	t.Setenv("PEERAGENT_STATE_DIR", t.TempDir())
	cwd := t.TempDir()
	store := jobs.NewStore(cwd)
	job, err := store.Create(cwd, jobs.ExecSpec{Agent: "codex", Model: "astra"}, "work")
	if err != nil {
		t.Fatal(err)
	}
	notify := jobOOMInboxNotifier(job.ID, cwd)
	notify("peeragent-"+job.ID+"-1.scope", 1)
	mb, err := store.Mailbox(job.ID)
	if err != nil || mb.UnreadCount() != 1 {
		t.Fatalf("mailbox = %+v err=%v", mb, err)
	}
	if !strings.Contains(mb.Inbox[0].Text, "peer memory limit") || !strings.Contains(mb.Inbox[0].Text, "heavy") {
		t.Fatalf("unexpected inbox notice: %q", mb.Inbox[0].Text)
	}
}

// Helper invoked inside a scoped turn by TestTurnChildWorkerSpawnsInsideTurnScope.
func TestScopeChildLaunchHelper(t *testing.T) {
	if os.Getenv("PEERAGENT_SCOPE_CHILD_HELPER") != "1" {
		return
	}
	childCWD := os.Getenv("PEERAGENT_HELPER_CHILD_CWD")
	pidOut := os.Getenv("PEERAGENT_HELPER_CHILD_PID")
	store := jobs.NewStore(childCWD)
	job, err := store.Create(childCWD, jobs.ExecSpec{Agent: "codex", Model: "astra"}, "nested child")
	if err != nil {
		t.Fatal(err)
	}
	launcher := ProcessLauncher{
		command: func(_ string, _ ...string) *exec.Cmd {
			return exec.Command("sleep", "600")
		},
	}
	worker, err := launcher.start("unused", job)
	if err != nil {
		t.Fatalf("start child from inside turn scope: %v", err)
	}
	pid := worker.cmd.Process.Pid
	if err := worker.cmd.Process.Release(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pidOut, []byte(fmt.Sprintf("%d %s\n", pid, job.ID)), 0o600); err != nil {
		t.Fatal(err)
	}
}

// Proves a child worker spawned FROM INSIDE a peer turn's scope moves to
// peerworkers.slice and survives when the parent turn's scope stops.
func TestTurnChildWorkerSpawnsInsideTurnScopeAndSurvives(t *testing.T) {
	requireLinuxSystemd(t)
	stateDir := t.TempDir()
	t.Setenv("PEERAGENT_STATE_DIR", stateDir)
	slice := newAppTestSlice(t)
	childCWD := t.TempDir()
	pidFile := filepath.Join(t.TempDir(), "child-worker.info")

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	ctx, finish, err := executil.WithMemoryGuard(ctx, executil.MemoryGuardOptions{
		JobID: "nestedchild" + strconv.Itoa(os.Getpid()),
		Slice: slice,
	})
	if err != nil {
		t.Fatal(err)
	}
	r, err := (executil.OSRunner{
		Env: []string{
			"PEERAGENT_SCOPE_CHILD_HELPER=1",
			"PEERAGENT_HELPER_CHILD_CWD=" + childCWD,
			"PEERAGENT_HELPER_CHILD_PID=" + pidFile,
			"PEERAGENT_STATE_DIR=" + stateDir,
		},
	}).Run(ctx, os.Args[0], []string{"-test.run=^TestScopeChildLaunchHelper$"}, childCWD, "")
	finish(&r)
	if err != nil || r.ExitCode != 0 {
		t.Fatalf("helper turn failed: exit=%d err=%v out=%s errOut=%s", r.ExitCode, err, r.Stdout, r.Stderr)
	}
	raw, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	fields := strings.Fields(string(raw))
	if len(fields) != 2 {
		t.Fatalf("bad child worker info: %q", string(raw))
	}
	childPID, err := strconv.Atoi(fields[0])
	if err != nil || childPID <= 1 {
		t.Fatalf("bad child pid %q", fields[0])
	}
	childUnit := "peeragent-worker-" + fields[1] + ".scope"
	t.Cleanup(func() {
		_ = syscall.Kill(childPID, syscall.SIGKILL)
		_ = exec.Command("systemctl", "--user", "stop", childUnit).Run()
	})
	if err := syscall.Kill(childPID, 0); err != nil {
		t.Fatalf("child worker %d spawned inside turn scope died when parent turn scope stopped: %v", childPID, err)
	}
	cg, err := os.ReadFile(fmt.Sprintf("/proc/%d/cgroup", childPID))
	if err != nil || !strings.Contains(string(cg), "/peerworkers.slice/"+childUnit) {
		t.Fatalf("child worker cgroup = %q (err=%v), want /peerworkers.slice/%s", string(cg), err, childUnit)
	}
}

// P1 proof 5 through Service.Delegate: with a user bus present and a stand-in
// systemd-run that exits 1, required mode fails as scope_unavailable without
// starting the agent; best-effort and no-user-bus modes run the agent and
// record why in metadata.memory_guard.
func TestWorkerProbeRefusalNeverStartsAgent(t *testing.T) {
	fakeBin := t.TempDir()
	agentMarker := filepath.Join(t.TempDir(), "agent-started")
	writeStub := func(name, body string) {
		if err := os.WriteFile(filepath.Join(fakeBin, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeStub("systemd-run", "echo 'bus error' >&2; exit 1")
	writeStub("systemctl", "exit 0")
	writeStub("claude", fmt.Sprintf(`touch %q; printf '{"type":"result","subtype":"success","result":"ok","session_id":"s1"}\n'`, agentMarker))

	busFile := filepath.Join(t.TempDir(), "bus")
	if err := os.WriteFile(busFile, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	svc := NewService(Options{})
	delegation := input.Delegation{
		Agent: "claude", Model: "sonnet", Effort: "high", CWD: t.TempDir(), TaskText: "work",
	}

	t.Run("required fails scope_unavailable and never starts agent", func(t *testing.T) {
		_ = os.Remove(agentMarker)
		t.Setenv("PATH", fakeBin+":/bin:/usr/bin")
		t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path="+busFile)
		t.Setenv(executil.ScopeEnvVar, "required")
		ctx, cancel := context.WithTimeout(t.Context(), 800*time.Millisecond)
		defer cancel()
		res, err := svc.Delegate(ctx, delegation)
		if !errors.Is(err, executil.ErrScopeUnavailable) || res.Status != result.StatusFailed || res.Failure != executil.FailureScopeUnavailable {
			t.Fatalf("expected scope_unavailable, got res=%+v err=%v", res, err)
		}
		if _, statErr := os.Stat(agentMarker); !os.IsNotExist(statErr) {
			t.Fatalf("agent started despite probe refusal")
		}
	})

	t.Run("best-effort runs agent and records fallback", func(t *testing.T) {
		_ = os.Remove(agentMarker)
		t.Setenv("PATH", fakeBin+":/bin:/usr/bin")
		t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path="+busFile)
		t.Setenv(executil.ScopeEnvVar, "best-effort")
		res, err := svc.Delegate(t.Context(), delegation)
		if err != nil || res.Status != result.StatusSuccess || !strings.Contains(res.Metadata.MemoryGuard, "best-effort") {
			t.Fatalf("best-effort Delegate: res=%+v err=%v", res, err)
		}
		if _, statErr := os.Stat(agentMarker); statErr != nil {
			t.Fatalf("agent did not run under best-effort: %v", statErr)
		}
	})

	t.Run("no user bus runs agent and says so", func(t *testing.T) {
		_ = os.Remove(agentMarker)
		t.Setenv("PATH", fakeBin+":/bin:/usr/bin")
		t.Setenv("DBUS_SESSION_BUS_ADDRESS", "")
		t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
		t.Setenv(executil.ScopeEnvVar, "required")
		res, err := svc.Delegate(t.Context(), delegation)
		if err != nil || res.Status != result.StatusSuccess || !strings.Contains(res.Metadata.MemoryGuard, "no systemd user bus") {
			t.Fatalf("no-bus Delegate: res=%+v err=%v", res, err)
		}
		if _, statErr := os.Stat(agentMarker); statErr != nil {
			t.Fatalf("agent did not run without user bus: %v", statErr)
		}
	})
}
