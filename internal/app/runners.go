package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"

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

// CheckHandles asks heavy, in one slice of `heavy wait`, whether it knows each
// handle and whether the job has already ended. A refusal names heavy's own
// words.
func CheckHandles(ctx context.Context, dir string, handles []RunnerHandle) ([]jobs.WaitMember, error) {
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
		if answer.Job != nil {
			members[i].Handle = fmt.Sprint(*answer.Job)
		}
		if handle.Given != members[i].Handle {
			members[i].Given = handle.Given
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

func firstLine(text string) string {
	text = strings.TrimSpace(text)
	if line, _, ok := strings.Cut(text, "\n"); ok {
		return line
	}
	return text
}

// WaitMembers waits on a sealed wait set with one `heavy wait`: `--all` over
// the required members (every member when none is required), or at the first
// member's end with --first. Then it asks heavy once whether each optional
// member has ended, so its state goes with the resume too. It returns heavy's
// answers for the resume prompt.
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
	args := []string{"wait"}
	if !first {
		args = append(args, "--all")
	}
	var names []string
	for _, member := range waited {
		args = append(args, member.Handle)
		names = append(names, member.Handle)
	}
	code, out, errText := runCommand(ctx, dir, "heavy", args...)
	answers := []string{fmt.Sprintf("heavy wait %s (exit %d):\n%s", strings.Join(names, " "), code, strings.TrimRight(out+errText, "\n"))}
	if len(optional) > 0 {
		if members, err := CheckHandles(context.Background(), dir, handlesOf(optional)); err == nil {
			for _, member := range members {
				state := "still going"
				if member.Ended {
					state = "ended"
				}
				answers = append(answers, fmt.Sprintf("heavy %s (optional): %s (%s)", member.Handle, state, member.State))
			}
		}
	}
	return answers
}

func handlesOf(members []jobs.WaitMember) []RunnerHandle {
	out := make([]RunnerHandle, 0, len(members))
	for _, member := range members {
		out = append(out, RunnerHandle{Kind: member.Kind, Handle: member.Handle, Given: member.Handle})
	}
	return out
}
