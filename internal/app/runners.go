package app

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/nklisch/peeragent/internal/executil"
	"github.com/nklisch/peeragent/internal/jobs"
)

// RunnerHeavy is the owner of everything a turn can wait on: every machine's
// jobs run in heavy, a Steam Deck run included (`heavy --machine steamdeck`).
// heavy checks a handle when a turn parks on it and waits on it when the turn's
// follower resumes it; a handle is never parsed from a report and no command
// comes from one. A member keeps its owner kind so the record says whose
// handle it is.
const RunnerHeavy = "heavy"

// RunnerHandle is one handle as a turn typed it, and the handle heavy takes.
type RunnerHandle struct {
	Kind   string
	Handle string
	Given  string
}

// ParseRunnerHandle reads one of heavy's handle forms: `heavy:JOB_ID`, as
// heavy's receipt prints it inside a peer turn, or a job number, `#N`, a job
// id, `pid:PID` or an exit file. Any other `kind:` prefix is refused.
func ParseRunnerHandle(raw string) (RunnerHandle, error) {
	text := strings.TrimSpace(raw)
	if text == "" {
		return RunnerHandle{}, errors.New("an empty handle")
	}
	if kind, rest, ok := strings.Cut(text, ":"); ok && kind != "pid" && !strings.ContainsAny(kind, "/.~") {
		if kind != RunnerHeavy {
			return RunnerHandle{}, fmt.Errorf("handle %q is not a heavy job: park takes heavy's handles (heavy:JOB_ID, a job number, an exit file or pid:PID); a Steam Deck run is a heavy job too (heavy --machine steamdeck)", raw)
		}
		if strings.TrimSpace(rest) == "" {
			return RunnerHandle{}, fmt.Errorf("handle %q names no job after heavy:", raw)
		}
		return RunnerHandle{Kind: RunnerHeavy, Handle: strings.TrimSpace(rest), Given: text}, nil
	}
	return RunnerHandle{Kind: RunnerHeavy, Handle: strings.TrimPrefix(text, "#"), Given: text}, nil
}

// runCommand runs heavy in dir with its output captured; a dir that no longer
// exists runs in the home folder, since a heavy handle does not depend on it.
func runCommand(ctx context.Context, dir string, name string, args ...string) (int, string, string) {
	cmd := exec.CommandContext(ctx, name, args...)
	if info, err := os.Stat(dir); err == nil && info.IsDir() {
		cmd.Dir = dir
	} else if home, err := os.UserHomeDir(); err == nil {
		cmd.Dir = home
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	code := 0
	var exit *exec.ExitError
	switch {
	case errors.As(err, &exit):
		code = exit.ExitCode()
	case err != nil:
		return 127, stdout.String(), err.Error()
	}
	return code, stdout.String(), stderr.String()
}

// heavyWaitResult is the part of `heavy wait --json` a check reads.
type heavyWaitResult struct {
	Handles  []heavyAnswer `json:"handles"`
	Contract struct {
		Kind  string `json:"kind"`
		Cause struct {
			Source string `json:"source"`
			Code   string `json:"code"`
			Facts  struct {
				Message string `json:"message"`
			} `json:"facts"`
		} `json:"cause"`
	} `json:"contract"`
}

type heavyAnswer struct {
	Handle      string   `json:"handle"`
	Job         *int     `json:"job"`
	JobID       string   `json:"job_id"`
	State       string   `json:"state"`
	Verdict     string   `json:"verdict"`
	Exit        *int     `json:"exit"`
	Tail        []string `json:"tail"`
	Detail      string   `json:"detail"`
	ClientScope string   `json:"client_scope"`
}

func (a heavyAnswer) ended() bool {
	switch a.Verdict {
	case "ended", "lost", "stalled":
		return true
	case "":
		return a.State != "" && !heavyLiveStates[a.State]
	default:
		return false
	}
}

func (a heavyAnswer) summary(optional bool) string {
	label := "heavy job #" + a.Handle
	if optional {
		label = "heavy " + a.Handle + " (optional)"
	}
	status := "still going"
	if a.ended() {
		status = "ended"
	}
	if a.Verdict == "lost" || a.Verdict == "stalled" {
		status = a.Verdict
	}
	line := label + " " + status + ": " + a.State
	if a.Exit != nil {
		line += fmt.Sprintf(" (exit %d)", *a.Exit)
	}
	if a.Detail != "" {
		line += "\n" + a.Detail
	}
	if len(a.Tail) > 0 {
		line += "\n" + strings.Join(a.Tail, "\n")
	}
	return line
}

// heavyLiveStates are the states of a heavy job that has not ended.
var heavyLiveStates = map[string]bool{"queued": true, "placing": true, "preparing": true, "running": true, "collecting": true, "awaiting_client": true}

var currentScopeUnit = executil.CurrentScopeUnit

// CheckHandles asks heavy, in one slice of `heavy wait`, whether it knows each
// handle and whether the job has already ended. A refusal names heavy's own
// words.
func CheckHandles(ctx context.Context, dir string, handles []RunnerHandle) ([]jobs.WaitMember, error) {
	return checkHandlesForScope(ctx, dir, handles, "")
}

func checkHandlesForScope(ctx context.Context, dir string, handles []RunnerHandle, selfScope string) ([]jobs.WaitMember, error) {
	members := make([]jobs.WaitMember, len(handles))
	args := []string{"wait", "--all", "--longest", "1s", "--json"}
	for i, handle := range handles {
		members[i] = jobs.WaitMember{Kind: RunnerHeavy, Handle: handle.Handle, Required: true}
		args = append(args, handle.Handle)
	}
	if len(handles) == 0 {
		return members, nil
	}
	code, out, errText := runCommand(ctx, dir, "heavy", args...)
	if code == 2 || code == 125 || code == 127 {
		return nil, fmt.Errorf("heavy refused a handle: %s", firstLine(errText+out))
	}
	var parsed heavyWaitResult
	if err := json.Unmarshal([]byte(out), &parsed); err != nil {
		return nil, fmt.Errorf("heavy wait gave no JSON answer (exit %d): %s", code, firstLine(errText+out))
	}
	selfUnit := executil.ScopeUnitName(selfScope)
	for i, handle := range handles {
		if i >= len(parsed.Handles) {
			break
		}
		answer := parsed.Handles[i]
		for _, each := range parsed.Handles {
			if each.Handle == handle.Handle {
				answer = each
				break
			}
		}
		if selfUnit != "" && answer.ClientScope != "" && executil.ScopeUnitName(answer.ClientScope) == selfUnit {
			return nil, fmt.Errorf("handle %s's heavy client sits in this turn's own scope (%s) and would die when this turn ends; submit it with `heavy --detach` so it leaves the turn's scope, or wait for it inside this turn if heavy runs it directly", handle.Given, selfUnit)
		}
		if answer.Job != nil {
			members[i].Handle = fmt.Sprint(*answer.Job)
		}
		if handle.Given != members[i].Handle {
			members[i].Given = handle.Given
		}
		members[i].JobID = answer.JobID
		members[i].State = answer.State
		members[i].Ended = answer.ended()
	}
	return members, nil
}

func firstLine(text string) string {
	text = strings.TrimSpace(text)
	if line, _, ok := strings.Cut(text, "\n"); ok {
		return line
	}
	return text
}

type heavyWaiter struct {
	dir    string
	run    func(context.Context, string, string, ...string) (int, string, string)
	say    func(string)
	warned bool
}

// A fresh wait re-reads heavy's records after a scheduler restart. Bound the
// client separately because an unreachable scheduler can outlast --longest.
func (w *heavyWaiter) slice(ctx context.Context, members []jobs.WaitMember, first bool, longest time.Duration) map[string]heavyAnswer {
	args := []string{"wait", "--json", "--longest", longest.String()}
	if !first {
		args = append(args, "--all")
	}
	for _, m := range members {
		args = append(args, m.Handle)
	}
	client, cancel := context.WithTimeout(ctx, longest+15*time.Second)
	_, out, stderr := w.run(client, w.dir, "heavy", args...)
	cancel()
	if ctx.Err() != nil {
		return nil
	}
	var result heavyWaitResult
	err := json.Unmarshal([]byte(out), &result)
	answers := make(map[string]heavyAnswer)
	cause := result.Contract.Cause
	if err == nil && result.Contract.Kind == "Refused" && cause.Source == RunnerHeavy &&
		(cause.Code == "not_found" || cause.Code == "wait_refused") {
		// A refusal can cover a whole batch. Never infer which member
		// was refused from the process exit or from the error text.
		if len(members) == 1 {
			handle := members[0].Handle
			answers[handle] = heavyAnswer{Handle: handle, Verdict: "lost", State: cause.Code, Detail: cause.Facts.Message}
		} else {
			for i, m := range members {
				if ctx.Err() != nil {
					break
				}
				if a, ok := w.slice(ctx, members[i:i+1], false, time.Second)[m.Handle]; ok {
					answers[m.Handle] = a
				}
			}
		}
		return answers
	}
	if err != nil || len(result.Handles) == 0 {
		if !w.warned && w.say != nil {
			detail := firstLine(cmp.Or(cause.Facts.Message, stderr, cause.Code))
			w.say(strings.TrimSpace("peeragent wait: heavy scheduler unavailable or gave no answer, still waiting. " + detail))
			w.warned = true
		}
		return nil
	}
	w.warned = false
	for _, a := range result.Handles {
		answers[a.Handle] = a
	}
	return answers
}

// WaitMembers keeps each result once heavy reports it. The wait command's
// own exit says nothing about an individual job's exit.
func WaitMembers(ctx context.Context, dir string, set jobs.WaitSet) []string {
	w := heavyWaiter{dir: dir, run: runCommand}
	return w.waitMembers(ctx, set)
}

func (w *heavyWaiter) waitMembers(ctx context.Context, set jobs.WaitSet) []string {
	first := set.Mode == jobs.WaitFirst
	var waited, optional []jobs.WaitMember
	for _, member := range set.Members {
		if first || member.Required {
			waited = append(waited, member)
		} else {
			optional = append(optional, member)
		}
	}
	if len(waited) == 0 {
		waited, optional = set.Members, nil
	}
	results := w.waitForEnds(ctx, waited, first)
	if ctx.Err() != nil {
		return nil
	}
	var lines []string
	for _, m := range waited {
		if a, ok := results[m.Handle]; ok {
			lines = append(lines, a.summary(false))
		}
	}
	if len(optional) > 0 {
		answers := w.slice(ctx, optional, false, time.Second)
		for _, m := range optional {
			if a, ok := answers[m.Handle]; ok {
				lines = append(lines, a.summary(true))
			}
		}
	}
	return lines
}

func (w *heavyWaiter) waitForEnds(ctx context.Context, pending []jobs.WaitMember, first bool) map[string]heavyAnswer {
	results := make(map[string]heavyAnswer)
	for len(pending) > 0 {
		answers := w.slice(ctx, pending, first, 30*time.Second)
		var remaining []jobs.WaitMember

		for _, m := range pending {
			a, ok := answers[m.Handle]
			if ok {
				results[m.Handle] = a
			}
			if !a.ended() {
				remaining = append(remaining, m)
			}
		}
		if len(remaining) == 0 || first && len(remaining) < len(pending) {
			break
		}
		pending = remaining
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(time.Second):
		}
	}
	return results
}
