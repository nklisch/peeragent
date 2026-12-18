package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nklisch/peeragent/internal/app"
	"github.com/nklisch/peeragent/internal/jobs"
	"github.com/nklisch/peeragent/internal/result"
)

func TestResumeOutlivesFollower(t *testing.T) {
	cwd, record := fakeCodexEnvironment(t)
	t.Setenv("PEERAGENT_FAKE_MODE", "live")
	t.Setenv("HEAVYD_DASHBOARD", "http://127.0.0.1:1")
	if err := os.WriteFile(filepath.Join(cwd, "bin", "heavy"), []byte(`#!/bin/sh
[ "$1" = wait ] || exit 2
echo '{"handles":[{"handle":"123","state":"succeeded","exit":0}]}'
`), 0755); err != nil {
		t.Fatal(err)
	}
	store := jobs.NewStore(cwd)
	parked, err := store.Create(cwd, jobs.ExecSpec{Agent: "codex", Model: "terra", Resume: "fake-session"}, "work")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.WriteWaitSet(parked.ID, jobs.WaitSet{Mode: jobs.WaitAll, Members: []jobs.WaitMember{{Kind: app.RunnerHeavy, Handle: "123", Required: true}}}); err != nil {
		t.Fatal(err)
	}
	if err := app.FinishJob(store, parked, result.Result{Status: result.StatusSuccess, Metadata: result.Metadata{AgentSession: "fake-session"}}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	follower := func() *exec.Cmd {
		cmd := exec.CommandContext(ctx, os.Args[0], "wait", parked.ID)
		cmd.Dir = cwd

		return cmd
	}
	first := follower()
	first.Stderr = os.Stderr
	if err := first.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if first.ProcessState == nil {
			first.Process.Kill()
			first.Wait()
		}
	}()
	original := waitForObservation(t, cwd, parked.ID, "job", func(r result.Result) bool { return r.Resume != nil })
	id := original.Resume.Job
	cleanupAsyncJob(t, cwd, id)
	waitForObservation(t, cwd, id, "--status", func(r result.Result) bool { return r.Metadata.LastMessage != "" })
	pid, err := store.ReadPID(id)
	if err != nil {
		t.Fatal(err)
	}
	// A process-tree stop also targets children in their own session.
	status, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(status), fmt.Sprintf("PPid:\t%d\n", first.Process.Pid)) {
		t.Error("resumed worker remains a child of the follower")
	}
	if err := first.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	first.Wait()
	second := follower()
	var output strings.Builder
	second.Stdout = &output
	progress, err := second.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := second.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if second.ProcessState == nil {
			second.Process.Kill()
			second.Wait()
		}
	}()
	lines := bufio.NewScanner(progress)
	if !lines.Scan() || !strings.Contains(lines.Text(), "following existing resume "+id) {
		t.Fatalf("replacement follower did not attach: %q (%v)", lines.Text(), lines.Err())
	}
	if err := os.WriteFile(os.Getenv("PEERAGENT_FAKE_GATE"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := second.Wait(); err != nil {
		t.Fatal(err)
	}
	var got result.Result
	if err := json.Unmarshal([]byte(output.String()), &got); err != nil {
		t.Fatal(err)
	}
	if got.Metadata.JobID != id || got.Status != result.StatusSuccess || got.TurnEnd == nil || got.TurnEnd.Kind != jobs.TurnFinished {
		t.Fatalf("wrong handback %s %s %#v", got.Metadata.JobID, got.Status, got.TurnEnd)
	}
	data, err := os.ReadFile(record)
	if err != nil {
		t.Fatal(err)
	}
	var calls []json.RawMessage
	if err := json.Unmarshal(data, &calls); err != nil || len(calls) != 1 {
		t.Fatalf("target ran %d times: %v", len(calls), err)
	}
}
