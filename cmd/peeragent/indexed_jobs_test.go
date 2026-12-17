package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nklisch/peeragent/internal/app"
	"github.com/nklisch/peeragent/internal/executil"
	"github.com/nklisch/peeragent/internal/jobs"
	"github.com/nklisch/peeragent/internal/result"
)

func TestRemovedWorktreeJobsAndResumeCLI(t *testing.T) {
	_, callsFile := fakeCodexEnvironment(t)
	cwd, caller, replacement := t.TempDir(), t.TempDir(), t.TempDir()
	job := indexedTestJob(t, cwd)
	job.Spec.Model, job.Spec.Effort = "gpt-6-astra", "xhigh"
	if err := jobs.NewStore(cwd).Save(job); err != nil {
		t.Fatal(err)
	}
	if err := app.RecordJobProgress(jobs.NewStore(cwd), job.ID, executil.Progress{Event: "thread.started", AgentSession: "removed-session"}); err != nil {
		t.Fatal(err)
	}
	terminalTestJob(t, job, result.StatusSuccess)
	if err := os.RemoveAll(cwd); err != nil {
		t.Fatal(err)
	}
	// The record of a job launched before records left the folder went with it.
	if err := os.RemoveAll(filepath.Dir(job.LogPath)); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(os.Getenv("PEERAGENT_STATE_DIR"), "index", "results")); err != nil {
		t.Fatal(err)
	}
	out, diagnostic, err := controlOutput(t, caller, "--jobs", "--all", "--json")
	if err != nil {
		t.Fatalf("listing: %s %s %v", out, diagnostic, err)
	}
	rows := decodeJobLines(t, out)
	if len(rows) != 1 || rows[0].JobID != job.ID || rows[0].AgentSession != "removed-session" || rows[0].Model != "gpt-6-astra" || rows[0].Effort != "xhigh" || rows[0].Summary != "finished" || rows[0].FinishedAt == nil || !rows[0].IndexedOnly {
		t.Fatalf("rows: %#v", rows)
	}
	for _, command := range []string{"--status", "--result", "--wait"} {
		res := cliResult(t, caller, command, job.ID)
		if res.Summary != "finished" || res.Metadata.Model != "gpt-6-astra" || res.Metadata.Effort != "xhigh" || res.Metadata.AgentSession != "removed-session" || !res.Metadata.IndexedOnly || res.Metadata.FinishedAt == nil || res.Metadata.IndexWarning != jobs.IndexedOnlyWarning {
			t.Fatalf("%s: %#v", command, res)
		}
	}
	out, diagnostic, err = controlOutput(t, caller, "--jobs", "--all", "--text")
	if err != nil || !strings.Contains(out, jobs.IndexedOnlyWarning) {
		t.Fatalf("text: %s %s %v", out, diagnostic, err)
	}
	t.Setenv("PEERAGENT_FAKE_MODE", "ordinary")
	out, diagnostic, err = controlOutput(t, caller, "--resume", "removed-session", "--cwd", replacement, "--no-preamble", "continue")
	exit, ok := err.(*exec.ExitError)
	if !ok || exit.ExitCode() != 1 {
		t.Fatalf("resume: %s %s %v", out, diagnostic, err)
	}
	resumed := decodeResult(t, []byte(out))
	if resumed.Metadata.Model != "gpt-6-astra" || resumed.Metadata.Effort != "xhigh" || resumed.Metadata.ResumeWarning != "" {
		t.Fatalf("resumed options: %#v", resumed)
	}
	data, err := os.ReadFile(callsFile)
	if err != nil {
		t.Fatal(err)
	}
	var calls []struct {
		Args []string
		CWD  string
	}
	if err := json.Unmarshal(data, &calls); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 1 || calls[0].CWD != replacement || !strings.Contains(strings.Join(calls[0].Args, " "), "--model gpt-6-astra") || !strings.Contains(strings.Join(calls[0].Args, " "), `model_reasoning_effort="xhigh"`) {
		t.Fatalf("target invocation: %#v", calls)
	}
	if _, err := os.Stat(cwd); !os.IsNotExist(err) {
		t.Fatalf("removed directory recreated: %v", err)
	}
}

// removedWorktreeJob is a job in its own worktree, with the test process as
// its recorded worker, whose worktree is then removed with the record in it.
// legacyTestJob is a job launched before records left their folder: its
// record lives in the folder and goes with it.
func legacyTestJob(t *testing.T, cwd string) (jobs.Job, jobs.Store) {
	t.Helper()
	store := jobs.Store{Root: filepath.Join(cwd, ".peeragent", "jobs")}
	job, err := store.Create(cwd, jobs.ExecSpec{Agent: "codex", Model: "gpt-6.1-sol", Effort: "high", JSON: true}, "work")
	if err != nil {
		t.Fatal(err)
	}
	if err := jobs.IndexJob(job.ID, cwd); err != nil {
		t.Fatal(err)
	}
	return job, store
}

func removedWorktreeJob(t *testing.T) jobs.Job {
	t.Helper()
	cwd := t.TempDir()
	job, store := legacyTestJob(t, cwd)
	if err := app.RecordJobProgress(store, job.ID, executil.Progress{Event: "thread.started", AgentSession: "removed-session"}); err != nil {
		t.Fatal(err)
	}
	if err := store.WritePID(job.ID, os.Getpid()); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(cwd); err != nil {
		t.Fatal(err)
	}
	return job
}

// finishWithReport finishes job as its worker would, with a final message.
func finishWithReport(t *testing.T, job jobs.Job, report string) {
	t.Helper()
	res := result.Result{Status: result.StatusSuccess, Summary: "landed", FinalMessage: &report, ChangedFiles: []string{}, Verification: []result.Verification{},
		Metadata: result.Metadata{JobID: job.ID, CWD: job.CWD, AgentSession: "removed-session"}}
	if err := app.FinishJob(jobs.NewStore(job.CWD), job, res); err != nil {
		t.Fatal(err)
	}
}

func controlExit(t *testing.T, dir string, args ...string) (result.Result, int) {
	t.Helper()
	out, diagnostic, err := controlOutput(t, dir, args...)
	code := 0
	if exit, ok := err.(*exec.ExitError); ok {
		code = exit.ExitCode()
	} else if err != nil {
		t.Fatalf("%q: %v %s", args, err, diagnostic)
	}
	return decodeResult(t, []byte(out)), code
}

// A job that finishes after its worktree is removed keeps its final result
// outside the worktree; waiting on it reads that result, exactly as a job
// finished with its folder in place does.
func TestJobFinishedAfterWorktreeRemovalKeepsItsResult(t *testing.T) {
	fakeCodexEnvironment(t)
	caller := t.TempDir()
	removed := removedWorktreeJob(t)
	// The agent's last words arrive after the removal: nowhere to record
	// them, and no error that would end its run.
	if err := app.RecordJobProgress(jobs.NewStore(removed.CWD), removed.ID, executil.Progress{Event: "item.completed", Message: "the builder's report"}); err != nil {
		t.Fatalf("progress after removal: %v", err)
	}
	finishWithReport(t, removed, "the builder's report")
	if _, err := os.Stat(removed.CWD); !os.IsNotExist(err) {
		t.Fatalf("progress or finishing recreated the removed worktree: %v", err)
	}
	// Control: the same job finished with its folder still there.
	kept := indexedTestJob(t, t.TempDir())
	finishWithReport(t, kept, "the builder's report")
	for _, command := range []string{"--wait", "--result"} {
		want, wantCode := controlExit(t, caller, command, kept.ID, "--cwd", kept.CWD)
		got, code := controlExit(t, caller, command, removed.ID, "--cwd", removed.CWD)
		if code != wantCode || got.Status != want.Status || got.Status != result.StatusSuccess || got.FinalMessage == nil || *got.FinalMessage != "the builder's report" ||
			got.Summary != want.Summary || got.Metadata.ExitCode != want.Metadata.ExitCode || got.Metadata.AgentSession != "removed-session" || got.Metadata.IndexedOnly {
			t.Fatalf("%s: removed %#v exit %d; control %#v exit %d", command, got, code, want, wantCode)
		}
	}
	got, code := controlExit(t, caller, "--status", removed.ID, "--cwd", removed.CWD)
	if code != 0 || got.Status != result.StatusSuccess || got.Metadata.IndexedOnly {
		t.Fatalf("status: %#v exit %d", got, code)
	}
}

// A job whose worktree was removed and whose worker is gone without keeping a
// result has ended; --wait and --result say its result was not kept and exit
// ExitResultNotKept, never "running" with exit 0. --status only reports.
func TestJobEndedWithItsWorktreeWithoutAResult(t *testing.T) {
	fakeCodexEnvironment(t)
	caller := t.TempDir()
	removed := removedWorktreeJob(t)
	entry, found, err := jobs.ReadIndexedJob(removed.ID)
	if err != nil || !found || entry.Worker == nil {
		t.Fatalf("indexed worker: %#v %v", entry, err)
	}
	// The recorded worker is now a different process: it died without finishing.
	entry.Worker.StartTime += "-other-process"
	if _, err := jobs.WriteIndexedJob(entry); err != nil {
		t.Fatal(err)
	}
	for _, command := range []string{"--wait", "--result", "--status"} {
		want := result.ExitResultNotKept
		if command == "--status" {
			want = 0
		}
		got, code := controlExit(t, caller, command, removed.ID, "--cwd", removed.CWD)
		first, _, _ := strings.Cut(got.Summary, "\n")
		if code != want || got.Status != result.StatusInterrupted || got.Metadata.StopReason != result.StopWorktreeRemoved ||
			!strings.HasPrefix(first, "ended: its worktree was removed; its result was not kept") || !strings.Contains(first, "--resume removed-session") {
			t.Fatalf("%s: %#v exit %d", command, got, code)
		}
	}
	// Control: a job with no worker on record at all reads the same.
	bare := t.TempDir()
	job, bareStore := legacyTestJob(t, bare)
	if err := app.RecordJobProgress(bareStore, job.ID, executil.Progress{Event: "thread.started", AgentSession: "bare-session"}); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(bare); err != nil {
		t.Fatal(err)
	}
	if got, code := controlExit(t, caller, "--wait", job.ID, "--cwd", bare); code != result.ExitResultNotKept || got.Metadata.StopReason != result.StopWorktreeRemoved {
		t.Fatalf("no worker: %#v exit %d", got, code)
	}
}

// A job whose worktree was removed while its worker is alive is still
// running: --wait keeps waiting, and returns its result once it finishes.
func TestWaitKeepsWaitingOnALiveJobWhoseWorktreeWasRemoved(t *testing.T) {
	fakeCodexEnvironment(t)
	removed := removedWorktreeJob(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "--wait", removed.ID, "--cwd", removed.CWD)
	cmd.Dir = t.TempDir()
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		t.Fatalf("wait returned while the worker lived: %v %s", err, out.String())
	case <-time.After(2 * time.Second):
	}
	// Control: the worker finishes, and the same waiter hands over its result.
	finishWithReport(t, removed, "the live job's report")
	if err := <-done; err != nil {
		t.Fatalf("wait: %v %s", err, out.String())
	}
	got := decodeResult(t, out.Bytes())
	if got.Status != result.StatusSuccess || got.FinalMessage == nil || *got.FinalMessage != "the live job's report" {
		t.Fatalf("handed over: %#v", got)
	}
}
