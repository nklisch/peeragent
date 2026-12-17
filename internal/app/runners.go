package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/nklisch/peeragent/internal/jobs"
)

// Runners are the owners of what a turn can wait on. Each checks a handle when
// a turn parks on it and waits on it when the turn's follower resumes it; a
// handle is never parsed from a report and no command comes from one.
const (
	RunnerHeavy      = "heavy"
	RunnerBenchQueue = "bench-queue"
	RunnerScreenshot = "screenshot"
)

// RunnerKinds lists the runners park accepts, for refusals.
var RunnerKinds = []string{RunnerHeavy, RunnerBenchQueue, RunnerScreenshot}

// How long a bench machine asleep or off the network is waited out: the job's
// end, not the link, is what is waited on.
const benchReconnectSeconds = "3600"

// A screenshot request queued behind a long build is waited on again in slices
// of this many minutes, up to screenshotWaitLimit.
const (
	screenshotSliceMinutes = "180"
	screenshotStillWaiting = 3
	screenshotWaitLimit    = 24 * time.Hour
)

// RunnerHandle is one handle as a turn typed it, split into its runner and the
// runner's own handle.
type RunnerHandle struct {
	Kind   string
	Handle string
	Given  string
}

// ParseRunnerHandle names a handle's runner: `bench-queue:ID` (or
// `bench-queue:MACHINE:ID`), `screenshot:ID`, `heavy:H`, and otherwise heavy's
// own forms (a job number, `#N`, a job id, `pid:PID`, an exit file).
func ParseRunnerHandle(raw string) (RunnerHandle, error) {
	text := strings.TrimSpace(raw)
	if text == "" {
		return RunnerHandle{}, errors.New("an empty handle")
	}
	if kind, rest, ok := strings.Cut(text, ":"); ok && kind != "pid" && !strings.ContainsAny(kind, "/.~") {
		switch kind {
		case RunnerBenchQueue, RunnerScreenshot, RunnerHeavy:
			if strings.TrimSpace(rest) == "" {
				return RunnerHandle{}, fmt.Errorf("handle %q names no job after %s:", raw, kind)
			}
			return RunnerHandle{Kind: kind, Handle: strings.TrimSpace(rest), Given: text}, nil
		default:
			return RunnerHandle{}, fmt.Errorf("handle %q names no runner peeragent waits on; runners: %s (a heavy job number, exit file or pid:PID needs no prefix)", raw, strings.Join(RunnerKinds, ", "))
		}
	}
	return RunnerHandle{Kind: RunnerHeavy, Handle: strings.TrimPrefix(text, "#"), Given: text}, nil
}

// runCommand runs a runner's command in dir with its output captured; a dir
// that no longer exists runs in the home folder, since the runner's handle does
// not depend on it.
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
	Handles []struct {
		Handle  string `json:"handle"`
		Job     *int   `json:"job"`
		JobID   string `json:"job_id"`
		State   string `json:"state"`
		Verdict string `json:"verdict"`
	} `json:"handles"`
}

// heavyLiveStates are the states of a heavy job that has not ended.
var heavyLiveStates = map[string]bool{"queued": true, "placing": true, "preparing": true, "running": true, "collecting": true, "awaiting_client": true}

// CheckHandles asks each handle's runner whether it knows it, and whether it
// has already ended. A refusal names the handle and the runner's own words.
func CheckHandles(ctx context.Context, dir string, handles []RunnerHandle) ([]jobs.WaitMember, error) {
	members := make([]jobs.WaitMember, len(handles))
	var heavyAt []int
	for i, handle := range handles {
		members[i] = jobs.WaitMember{Kind: handle.Kind, Handle: handle.Handle, Required: true}
		if handle.Given != handle.Handle && handle.Given != handle.Kind+":"+handle.Handle {
			members[i].Given = handle.Given
		}
		switch handle.Kind {
		case RunnerHeavy:
			heavyAt = append(heavyAt, i)
		case RunnerBenchQueue:
			state, err := checkBench(ctx, dir, handle.Handle)
			if err != nil {
				return nil, err
			}
			members[i].State, members[i].Ended = state, state != "queued" && state != "running" && state != "preempted" && state != "uploading"
		case RunnerScreenshot:
			code, out, errText := runCommand(ctx, dir, "python3", "tools/screenshots.py", "wait", handle.Handle, "--max-minutes", "0")
			switch code {
			case screenshotStillWaiting:
				members[i].State = "waiting"
			case 0, 1, 75:
				members[i].State, members[i].Ended = "ended", true
			default:
				return nil, fmt.Errorf("screenshot:%s is not a request the screenshot agent of %s knows (exit %d): %s", handle.Handle, dir, code, firstLine(errText+out))
			}
		}
	}
	if len(heavyAt) == 0 {
		return members, nil
	}
	args := []string{"wait", "--all", "--longest", "1s", "--json"}
	for _, i := range heavyAt {
		args = append(args, handles[i].Handle)
	}
	code, out, errText := runCommand(ctx, dir, "heavy", args...)
	if code == 2 || code == 125 || code == 127 {
		return nil, fmt.Errorf("heavy refused a handle: %s", firstLine(errText+out))
	}
	var parsed heavyWaitResult
	if err := json.Unmarshal([]byte(out), &parsed); err != nil {
		return nil, fmt.Errorf("heavy wait gave no JSON answer (exit %d): %s", code, firstLine(errText+out))
	}
	for n, i := range heavyAt {
		if n >= len(parsed.Handles) {
			break
		}
		answer := parsed.Handles[n]
		for _, each := range parsed.Handles {
			if each.Handle == handles[i].Handle {
				answer = each
				break
			}
		}
		if answer.Job != nil {
			members[i].Handle = fmt.Sprint(*answer.Job)
			if handles[i].Given != members[i].Handle {
				members[i].Given = handles[i].Given
			}
		}
		members[i].JobID = answer.JobID
		members[i].State = answer.State
		// heavy's verdict says whether the job still goes; an older heavy
		// gives only its state.
		if answer.Verdict != "" {
			members[i].Ended = answer.Verdict != "going"
		} else {
			members[i].Ended = answer.State != "" && !heavyLiveStates[answer.State]
		}
	}
	return members, nil
}

func checkBench(ctx context.Context, dir, handle string) (string, error) {
	code, out, errText := runCommand(ctx, dir, "bench-queue", "show", handle, "--json")
	if code != 0 {
		return "", fmt.Errorf("bench-queue does not know job %s (exit %d): %s", handle, code, firstLine(errText+out))
	}
	var parsed struct {
		Job struct {
			State string `json:"state"`
		} `json:"job"`
	}
	if err := json.Unmarshal([]byte(out), &parsed); err != nil || parsed.Job.State == "" {
		return "", fmt.Errorf("bench-queue show %s gave no job state", handle)
	}
	return parsed.Job.State, nil
}

func firstLine(text string) string {
	text = strings.TrimSpace(text)
	if line, _, ok := strings.Cut(text, "\n"); ok {
		return line
	}
	return text
}

// memberEnd is one runner's answer for some members of a wait set.
type memberEnd struct {
	label  string
	code   int
	output string
}

// WaitMembers waits on a sealed wait set through each member's runner and
// returns each runner's answer, in member order. With first, it returns at the
// first runner to answer and stops the rest, which are this process's own
// children. Otherwise it waits for every required member (every member when
// none is required) and then asks each other member's runner once whether it
// has ended, so its answer goes with the resume too.
func WaitMembers(ctx context.Context, dir string, set jobs.WaitSet) []string {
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
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	groups := groupByRunner(waited, first)
	ends := make(chan memberEnd, len(groups))
	var wg sync.WaitGroup
	for _, group := range groups {
		wg.Add(1)
		go func(group []jobs.WaitMember) {
			defer wg.Done()
			ends <- waitGroup(ctx, dir, group, first)
		}(group)
	}
	go func() { wg.Wait(); close(ends) }()
	var answers []memberEnd
	for end := range ends {
		answers = append(answers, end)
		if first {
			cancel()
			break
		}
	}
	if len(optional) > 0 {
		if members, err := CheckHandles(context.Background(), dir, handlesOf(optional)); err == nil {
			for _, member := range members {
				state := "still going"
				if member.Ended {
					state = "ended"
				}
				answers = append(answers, memberEnd{label: member.Kind + " " + member.Handle + " (optional)", output: state + " (" + member.State + ")"})
			}
		}
	}
	sort.SliceStable(answers, func(i, j int) bool { return answers[i].label < answers[j].label })
	out := make([]string, 0, len(answers))
	for _, answer := range answers {
		out = append(out, fmt.Sprintf("%s (exit %d):\n%s", answer.label, answer.code, strings.TrimRight(answer.output, "\n")))
	}
	return out
}

func handlesOf(members []jobs.WaitMember) []RunnerHandle {
	out := make([]RunnerHandle, 0, len(members))
	for _, member := range members {
		out = append(out, RunnerHandle{Kind: member.Kind, Handle: member.Handle, Given: member.Handle})
	}
	return out
}

// groupByRunner puts heavy's members in one group (heavy waits on several
// handles at once, first or all); each other member waits alone.
func groupByRunner(members []jobs.WaitMember, first bool) [][]jobs.WaitMember {
	var heavyGroup []jobs.WaitMember
	var groups [][]jobs.WaitMember
	for _, member := range members {
		if member.Kind == RunnerHeavy {
			heavyGroup = append(heavyGroup, member)
			continue
		}
		groups = append(groups, []jobs.WaitMember{member})
	}
	if len(heavyGroup) > 0 {
		groups = append([][]jobs.WaitMember{heavyGroup}, groups...)
	}
	return groups
}

func waitGroup(ctx context.Context, dir string, group []jobs.WaitMember, first bool) memberEnd {
	switch group[0].Kind {
	case RunnerHeavy:
		args := []string{"wait"}
		if !first {
			args = append(args, "--all")
		}
		var names []string
		for _, member := range group {
			args = append(args, member.Handle)
			names = append(names, member.Handle)
		}
		code, out, errText := runCommand(ctx, dir, "heavy", args...)
		return memberEnd{label: "heavy wait " + strings.Join(names, " "), code: code, output: out + errText}
	case RunnerBenchQueue:
		code, out, errText := runCommand(ctx, dir, "bench-queue", "wait", group[0].Handle, "--reconnect-for", benchReconnectSeconds)
		return memberEnd{label: "bench-queue " + group[0].Handle, code: code, output: out + errText}
	case RunnerScreenshot:
		deadline := time.Now().Add(screenshotWaitLimit)
		for {
			code, out, errText := runCommand(ctx, dir, "python3", "tools/screenshots.py", "wait", group[0].Handle, "--max-minutes", screenshotSliceMinutes)
			if code != screenshotStillWaiting || time.Now().After(deadline) || ctx.Err() != nil {
				return memberEnd{label: "screenshot " + group[0].Handle, code: code, output: out + errText}
			}
		}
	}
	return memberEnd{label: group[0].Kind + " " + group[0].Handle, code: 2, output: "no runner waits on " + group[0].Kind}
}
