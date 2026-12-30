package app

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/nklisch/peeragent/internal/executil"
	"github.com/nklisch/peeragent/internal/input"
	"github.com/nklisch/peeragent/internal/jobs"
	"github.com/nklisch/peeragent/internal/result"
)

func TestDelegateSuccess(t *testing.T) {
	executor := &fakeExecutor{result: executil.Result{ExitCode: 0, Stdout: "done", AgentSession: "session-1"}}
	service := NewService(Options{Executor: executor})
	delegation := normalizedDelegation(t, input.Delegation{TaskText: "do work", CWD: "/repo"})

	got, err := service.Delegate(context.Background(), delegation)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != result.StatusSuccess || got.Metadata.AgentSession != "session-1" {
		t.Fatalf("result = %#v", got)
	}
	if !reflect.DeepEqual(executor.got, delegation) {
		t.Fatalf("executor request = %#v, want %#v", executor.got, delegation)
	}
}

func TestDelegateTargetFailureIsStructuredResult(t *testing.T) {
	executor := &fakeExecutor{result: executil.Result{ExitCode: 23, Stderr: "target failed"}}
	service := NewService(Options{Executor: executor})
	delegation := normalizedDelegation(t, input.Delegation{TaskText: "do work", CWD: "/repo"})

	got, err := service.Delegate(context.Background(), delegation)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != result.StatusFailed || got.Metadata.ExitCode != 23 {
		t.Fatalf("result = %#v", got)
	}
}

func TestProviderFilterResultExplainsStopAndPreservesDiagnostic(t *testing.T) {
	const diagnostic = "This content was flagged for possible cybersecurity risk. If this seems wrong, try rephrasing your request."
	for _, failure := range []string{"policy_refusal", "", "other_failure"} {
		execution := executil.Result{ExitCode: 1, Stdout: "Checks are continuing.", FinalMessage: "Checks are continuing.", Failure: failure, FailureMessage: diagnostic}
		got := ResultFromExecution(input.Delegation{Agent: "codex", Resume: "filtered-session"}, execution, nil)
		if got.Status != result.StatusFailed || got.Failure != failure || got.Metadata.AgentSession != "filtered-session" || got.FinalMessage != nil {
			t.Fatalf("result: %#v", got)
		}
		if failure == "policy_refusal" {
			if got.Metadata.StopReason != "provider_safety_filter" || got.Metadata.StopMessage != diagnostic {
				t.Fatalf("missing diagnostic: %#v", got)
			}
			for _, want := range []string{"Stopped by OpenAI's safety filter.", "Resuming this session is likely to fail the same way", "fresh session for unrelated steps"} {
				if !strings.Contains(got.Summary, want) || !strings.Contains(result.FormatText(got), want) {
					t.Fatalf("missing %q: %#v", want, got)
				}
			}
			if !strings.Contains(result.FormatText(got), "stop_reason: provider_safety_filter") {
				t.Fatal("text output lost stop metadata")
			}
		} else {
			want := "Codex exited with non-zero status 1"
			if failure != "" {
				want = diagnostic
			}
			if got.Summary != want || got.Metadata.StopReason != "" || got.Metadata.StopMessage != "" {
				t.Fatalf("ordinary failure changed: %#v", got)
			}
		}
	}
}

func TestDelegateInfrastructureFailureReturnsStructuredFailureAndError(t *testing.T) {
	expected := errors.New("runner unavailable")
	executor := &fakeExecutor{err: expected}
	service := NewService(Options{Executor: executor})
	delegation := normalizedDelegation(t, input.Delegation{TaskText: "do work", CWD: "/repo"})

	got, err := service.Delegate(context.Background(), delegation)
	if !errors.Is(err, expected) {
		t.Fatalf("error = %v, want %v", err, expected)
	}
	if got.Status != result.StatusFailed || got.Summary != expected.Error() {
		t.Fatalf("result = %#v", got)
	}
}

func TestDelegateRejectsCancelledContextBeforeExecution(t *testing.T) {
	executor := &fakeExecutor{}
	service := NewService(Options{Executor: executor})
	delegation := normalizedDelegation(t, input.Delegation{TaskText: "do work", CWD: "/repo"})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	got, err := service.Delegate(ctx, delegation)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context canceled", err)
	}
	if got.Status != result.StatusRefused || executor.called {
		t.Fatalf("result = %#v, executor called = %v", got, executor.called)
	}
}

func TestLaunchUsesInjectedLauncherAndPersistsRequest(t *testing.T) {
	launcher := &fakeLauncher{}
	service := NewService(Options{
		Launcher: launcher,
		Executable: func() (string, error) {
			return "/bin/peeragent", nil
		},
	})
	delegation := normalizedDelegation(t, input.Delegation{
		TaskText:   "do work",
		CWD:        t.TempDir(),
		Agent:      "claude",
		FullAccess: true,
		Profile:    "profile-a",
		Effort:     "xhigh",
		Model:      "fable",
		Resume:     "session-1",
	})

	got, err := service.Launch(context.Background(), delegation)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != result.StatusRunning || got.Metadata.JobID == "" {
		t.Fatalf("result = %#v", got)
	}
	if launcher.job.ID != got.Metadata.JobID {
		t.Fatalf("job = %#v, result = %#v", launcher.job, got)
	}
	if launcher.job.Spec.Agent != "claude" || launcher.job.Spec.Access != "full-access" || !launcher.job.Spec.FullAccess {
		t.Fatalf("spec = %#v", launcher.job.Spec)
	}
	if launcher.job.Spec.JSON != true {
		t.Fatal("async job must persist machine-readable result mode")
	}
}

func TestProcessLauncherKillsChildWhenPIDPersistenceFails(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("process-group cleanup is unix-only")
	}

	cwd := t.TempDir()
	store := jobs.NewStore(cwd)
	job, err := store.Create(cwd, testJobSpec(), "do work")
	if err != nil {
		t.Fatal(err)
	}
	expected := errors.New("pid persistence failed")
	var (
		gotExecutable string
		gotArgs       []string
		startedPID    int
		startedGroup  bool
	)
	launcher := ProcessLauncher{
		command: func(executable string, args ...string) *exec.Cmd {
			gotExecutable = executable
			gotArgs = append([]string(nil), args...)
			return processLauncherHelperCommand(t)
		},
		writePID: func(_ jobs.Store, _ string, pid int) error {
			startedPID = pid
			startedGroup = jobs.ProcessGroupExists(pid)
			return expected
		},
	}

	err = launcher.Launch("/bin/peeragent", job)
	if !errors.Is(err, expected) {
		t.Fatalf("error = %v, want %v", err, expected)
	}
	if gotExecutable != "/bin/peeragent" {
		t.Fatalf("executable = %q, want /bin/peeragent", gotExecutable)
	}
	if want := []string{"--job-run", job.ID, "--cwd", job.CWD, "--job-attempt", job.Attempt}; !reflect.DeepEqual(gotArgs, want) {
		t.Fatalf("launch args = %#v, want %#v", gotArgs, want)
	}
	if startedPID <= 1 || !startedGroup {
		t.Fatalf("started child = pid %d, process group present before cleanup = %v", startedPID, startedGroup)
	}
	if jobs.ProcessGroupExists(startedPID) {
		t.Fatalf("process group %d still exists after pid persistence failure", startedPID)
	}
	if _, err := store.ReadPID(job.ID); !os.IsNotExist(err) {
		t.Fatalf("ReadPID after pid persistence failure = %v, want missing pid", err)
	}
}

func TestProcessLauncherKillsChildAndRemovesPIDWhenReleaseFails(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("process-group cleanup is unix-only")
	}

	cwd := t.TempDir()
	store := jobs.NewStore(cwd)
	job, err := store.Create(cwd, testJobSpec(), "do work")
	if err != nil {
		t.Fatal(err)
	}
	expected := errors.New("process release failed")
	var (
		gotExecutable      string
		gotArgs            []string
		releaseCalled      bool
		releasePID         int
		groupBeforeCleanup bool
		persistedPID       int
		persistErr         error
	)
	launcher := ProcessLauncher{
		command: func(executable string, args ...string) *exec.Cmd {
			gotExecutable = executable
			gotArgs = append([]string(nil), args...)
			return processLauncherHelperCommand(t)
		},
		releaseProcess: func(process *os.Process) error {
			releaseCalled = true
			releasePID = process.Pid
			groupBeforeCleanup = jobs.ProcessGroupExists(process.Pid)
			persistedPID, persistErr = store.ReadPID(job.ID)
			return expected
		},
	}

	err = launcher.Launch("/bin/peeragent", job)
	if !errors.Is(err, expected) {
		t.Fatalf("error = %v, want %v", err, expected)
	}
	if gotExecutable != "/bin/peeragent" {
		t.Fatalf("executable = %q, want /bin/peeragent", gotExecutable)
	}
	if want := []string{"--job-run", job.ID, "--cwd", job.CWD, "--job-attempt", job.Attempt}; !reflect.DeepEqual(gotArgs, want) {
		t.Fatalf("launch args = %#v, want %#v", gotArgs, want)
	}
	if !releaseCalled || releasePID <= 1 || !groupBeforeCleanup {
		t.Fatalf("release called = %v, pid = %d, process group before cleanup = %v", releaseCalled, releasePID, groupBeforeCleanup)
	}
	if persistErr != nil || persistedPID != releasePID {
		t.Fatalf("pid at release = %d, err = %v, want persisted pid %d", persistedPID, persistErr, releasePID)
	}
	if jobs.ProcessGroupExists(releasePID) {
		t.Fatalf("process group %d still exists after release failure", releasePID)
	}
	if _, err := store.ReadPID(job.ID); !os.IsNotExist(err) {
		t.Fatalf("ReadPID after release failure = %v, want missing pid", err)
	}
}

func TestProcessLauncherLongLivedHelper(t *testing.T) {
	if os.Getenv("PEERAGENT_PROCESS_LAUNCHER_HELPER") != "1" {
		return
	}
	select {}
}

func processLauncherHelperCommand(t *testing.T) *exec.Cmd {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(executable, "-test.run=^TestProcessLauncherLongLivedHelper$", "--")
	cmd.Env = append(os.Environ(), "PEERAGENT_PROCESS_LAUNCHER_HELPER=1")
	return cmd
}

func TestLaunchInfrastructureFailureReturnsErrorAndFailedResult(t *testing.T) {
	expected := errors.New("cannot start child")
	launcher := &fakeLauncher{err: expected}
	service := NewService(Options{
		Launcher: launcher,
		Executable: func() (string, error) {
			return "/bin/peeragent", nil
		},
	})
	delegation := normalizedDelegation(t, input.Delegation{TaskText: "do work", CWD: t.TempDir()})

	got, err := service.Launch(context.Background(), delegation)
	if !errors.Is(err, expected) {
		t.Fatalf("error = %v, want %v", err, expected)
	}
	if got.Status != result.StatusFailed || got.Metadata.JobID == "" {
		t.Fatalf("result = %#v", got)
	}
}

func TestLaunchReturnsPersistedJobIDWhenExecutableResolutionFails(t *testing.T) {
	expected := errors.New("executable unavailable")
	service := NewService(Options{
		Executable: func() (string, error) { return "", expected },
	})
	delegation := normalizedDelegation(t, input.Delegation{TaskText: "do work", CWD: t.TempDir()})

	got, err := service.Launch(context.Background(), delegation)
	if !errors.Is(err, expected) {
		t.Fatalf("error = %v, want %v", err, expected)
	}
	if got.Status != result.StatusFailed || got.Metadata.JobID == "" {
		t.Fatalf("result = %#v", got)
	}
}

type fakeExecutor struct {
	result executil.Result
	err    error
	got    input.Delegation
	called bool
}

func (f *fakeExecutor) Execute(_ context.Context, delegation input.Delegation) (executil.Result, error) {
	f.called = true
	f.got = delegation
	return f.result, f.err
}

type fakeLauncher struct {
	job jobs.Job
	err error
}

func (f *fakeLauncher) Launch(_ string, job jobs.Job) error {
	f.job = job
	return f.err
}

func normalizedDelegation(t *testing.T, raw input.Delegation) input.Delegation {
	t.Helper()
	got, err := input.NormalizeDelegation(raw, func() (string, error) { return "/repo", nil })
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestIndexFailureWarnsWithoutPreventingExecution(t *testing.T) {
	root := t.TempDir()
	state := root + "/not-a-directory"
	if err := os.WriteFile(state, []byte("occupied"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PEERAGENT_STATE_DIR", state)
	launcher := &fakeLauncher{}
	executor := &fakeExecutor{result: executil.Result{AgentSession: "session-warning"}}
	service := NewService(Options{Launcher: launcher, Executor: executor, Executable: func() (string, error) { return "unused", nil }})
	delegation := normalizedDelegation(t, input.Delegation{TaskText: "do work", CWD: root})
	launched, err := service.Launch(context.Background(), delegation)
	if err != nil || launched.Status != result.StatusRunning || launched.Metadata.IndexWarning == "" || launcher.job.ID == "" {
		t.Fatalf("launch = %#v, %v", launched, err)
	}
	res, err := service.Delegate(context.Background(), delegation)
	if err != nil || res.Status != result.StatusSuccess || res.Metadata.IndexWarning == "" {
		t.Fatalf("delegation = %#v, %v", res, err)
	}
}
