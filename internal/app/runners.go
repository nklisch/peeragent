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
	"sync"
	"time"

	"github.com/nklisch/peeragent/internal/executil"
	"github.com/nklisch/peeragent/internal/heavy"
	"github.com/nklisch/peeragent/internal/jobs"
)

// RunnerHeavy is the owner of compute jobs: every machine's jobs run in heavy,
// a Steam Deck run included (`heavy --machine steamdeck`). heavy checks a
// handle when a turn parks on it and waits on it when the turn's follower
// resumes it; a handle is never parsed from a report and no command comes from
// one. A member keeps its owner kind so the record says whose handle it is.
const RunnerHeavy = "heavy"

// RunnerHandle is one handle as a turn typed it, and the handle its owner takes.
type RunnerHandle struct {
	Kind   string
	Handle string
	Given  string
}

// ParseRunnerHandle reads heavy's handle forms (`heavy:JOB_ID`, a job number,
// `#N`, a job id, `pid:PID` or an exit file) and `wait:FOLDER` (a folder with
// wait.json and <revision>/result). Any other `kind:` prefix is refused.
func ParseRunnerHandle(raw string) (RunnerHandle, error) {
	text := strings.TrimSpace(raw)
	if text == "" {
		return RunnerHandle{}, errors.New("an empty handle")
	}
	if kind, rest, ok := strings.Cut(text, ":"); ok && kind != "pid" && !strings.ContainsAny(kind, "/.~") {
		switch kind {
		case RunnerHeavy:
			if strings.TrimSpace(rest) == "" {
				return RunnerHandle{}, fmt.Errorf("handle %q names no job after heavy:", raw)
			}
			return RunnerHandle{Kind: RunnerHeavy, Handle: strings.TrimSpace(rest), Given: text}, nil
		case RunnerWait:
			if strings.TrimSpace(rest) == "" {
				return RunnerHandle{}, fmt.Errorf("handle %q names no folder after wait:", raw)
			}
			return RunnerHandle{Kind: RunnerWait, Handle: strings.TrimSpace(rest), Given: text}, nil
		default:
			return RunnerHandle{}, fmt.Errorf("handle %q is not a supported wait handle: park takes heavy's handles (heavy:JOB_ID, a job number, an exit file or pid:PID) or wait:FOLDER; a Steam Deck run is a heavy job too (heavy --machine steamdeck)", raw)
		}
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
				Handle  string `json:"handle"`
			} `json:"facts"`
		} `json:"cause"`
	} `json:"contract"`
}

type heavyAnswer struct {
	Outpaced    int      `json:"outpaced"`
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
		return a.State != "" && !heavy.Live(a.State)
	default:
		return false
	}
}

// failed reports whether a heavy handle failed by itself: its command ended
// other than 0, or the job was lost. A job somebody cancelled or replaced
// (`state == "cancelled"` with `verdict != "lost"`) does not count as a failure:
// it counts as ended and lets the remaining handles go on.
func (a heavyAnswer) failed() bool {
	if a.Verdict == "lost" {
		return true
	}
	if !a.ended() || a.Verdict == "stalled" {
		return false
	}
	if a.State == "cancelled" {
		return false
	}
	if a.Exit != nil && *a.Exit != 0 {
		return true
	}
	return a.State != "" && a.State != "succeeded"
}

func memberStateFailed(m jobs.WaitMember) bool {
	if m.Kind == RunnerWait {
		return m.State == "never"
	}
	switch m.State {
	case "failed", "errored", "timed_out", "not_found", "wait_refused":
		return true
	default:
		return false
	}
}

func memberHandleToken(m jobs.WaitMember) string {
	switch m.Kind {
	case RunnerWait:
		return RunnerWait + ":" + m.Handle
	case RunnerHeavy:
		return RunnerHeavy + ":" + strings.TrimPrefix(m.Handle, RunnerHeavy+":")
	default:
		return m.Handle
	}
}

func shellQuoteToken(s string) string {
	if s != "" && !strings.ContainsAny(s, " \t\n'\"\\$`!&|;()<>*?[]{}") {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func reparkCommand(openRequired, openOptional []jobs.WaitMember) string {
	parts := make([]string, 0, 2+len(openRequired)+2*len(openOptional))
	parts = append(parts, "peeragent", "park")
	for _, m := range openRequired {
		parts = append(parts, shellQuoteToken(memberHandleToken(m)))
	}
	for _, m := range openOptional {
		parts = append(parts, "--optional", shellQuoteToken(memberHandleToken(m)))
	}
	return strings.Join(parts, " ")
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

var currentScopeUnit = executil.CurrentScopeUnit

// CheckHandles asks heavy, in one slice of `heavy wait`, whether it knows each
// handle and whether the job has already ended. A refusal names heavy's own
// words.
func CheckHandles(ctx context.Context, dir string, handles []RunnerHandle) ([]jobs.WaitMember, error) {
	return checkHandlesForScope(ctx, dir, handles, "", 0, false)
}

func checkHandlesForScope(ctx context.Context, dir string, handles []RunnerHandle, selfScope string, workerPID int, checkTurn bool) ([]jobs.WaitMember, error) {
	members := make([]jobs.WaitMember, len(handles))
	if len(handles) == 0 {
		return members, nil
	}
	var heavyIdx []int
	args := []string{"wait", "--all", "--longest", "1s", "--json"}
	for i, handle := range handles {
		switch handle.Kind {
		case RunnerWait:
			member, err := checkWaitMember(ctx, dir, handle, selfScope, workerPID, checkTurn)
			if err != nil {
				return nil, err
			}
			members[i] = member
		default:
			members[i] = jobs.WaitMember{Kind: RunnerHeavy, Handle: handle.Handle, Required: true}
			heavyIdx = append(heavyIdx, i)
			args = append(args, handle.Handle)
		}
	}
	if len(heavyIdx) == 0 {
		return members, nil
	}
	code, out, errText := runCommand(ctx, dir, "heavy", args...)
	var parsed heavyWaitResult
	parsedOK := json.Unmarshal([]byte(out), &parsed) == nil
	if parsedOK && parsed.Contract.Kind == "Refused" {
		return nil, fmt.Errorf("heavy refused a handle: %s", firstLine(cmp.Or(parsed.Contract.Cause.Facts.Message, errText+out)))
	}
	if !parsedOK || len(parsed.Handles) == 0 {
		if code == 2 || code == 125 || code == 127 {
			return nil, fmt.Errorf("heavy refused a handle: %s", firstLine(errText+out))
		}
		return nil, fmt.Errorf("heavy wait gave no JSON answer (exit %d): %s", code, firstLine(errText+out))
	}
	selfUnit := executil.ScopeUnitName(selfScope)
	for pos, idx := range heavyIdx {
		handle := handles[idx]
		if pos >= len(parsed.Handles) {
			break
		}
		answer := parsed.Handles[pos]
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
			members[idx].Handle = fmt.Sprint(*answer.Job)
		}
		if handle.Given != members[idx].Handle {
			members[idx].Given = handle.Given
		}
		members[idx].JobID = answer.JobID
		members[idx].State = answer.State
		members[idx].Ended = answer.ended()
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

var (
	heavySliceDuration   = 30 * time.Second
	upgradeCheckInterval = 10 * time.Second
)

type heavyWaiter struct {
	dir           string
	run           func(context.Context, string, string, ...string) (int, string, string)
	say           func(string)
	shouldUpgrade func() bool
	hub           *heavyHub // asks for every wait in this process at once
	warned        bool
	warning       *queueWarning
}

// A fresh wait re-reads heavy's records after a scheduler restart. Bound the
// client separately because an unreachable scheduler can outlast --longest.
func (w *heavyWaiter) slice(ctx context.Context, members []jobs.WaitMember, first bool, longest time.Duration) map[string]heavyAnswer {
	if w.hub != nil {
		return w.hub.ask(ctx, members, longest)
	}
	args := []string{"wait", "--json", "--longest", heavyDuration(longest)}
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

// WaitMembers keeps each result once its owner reports it. The wait command's
// own exit says nothing about an individual job's exit.
func WaitMembers(ctx context.Context, dir string, set jobs.WaitSet) []string {
	w := heavyWaiter{dir: dir, run: runCommand}
	return w.waitMembersWithOutcome(ctx, set).Lines
}

func (w *heavyWaiter) waitMembers(ctx context.Context, set jobs.WaitSet) []string {
	return w.waitMembersWithOutcome(ctx, set).Lines
}

type waitPollHit struct {
	rev string
	res parsedWaitResult
}

func waitPollEvery() time.Duration {
	if followInterval > 0 && followInterval < time.Second {
		return followInterval
	}
	return time.Second
}

func (w *heavyWaiter) waitMembersWithOutcome(ctx context.Context, set jobs.WaitSet) waitOutcome {
	first := set.Mode == jobs.WaitFirst
	failFast := !first && set.Mode != jobs.WaitEvery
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
	var heavyWaited, waitWaited []jobs.WaitMember
	for _, m := range waited {
		if m.Kind == RunnerWait {
			waitWaited = append(waitWaited, m)
		} else {
			heavyWaited = append(heavyWaited, m)
		}
	}
	var heavyResults map[string]heavyAnswer
	var heavyUpgrade bool
	var files waitFilesSeen
	if len(heavyWaited) > 0 && len(waitWaited) > 0 {
		raceCtx, raceCancel := context.WithCancel(ctx)
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			got, upg := w.waitForEnds(raceCtx, heavyWaited, first, failFast)
			heavyResults, heavyUpgrade = got, upg
			if upg {
				raceCancel()
				return
			}
			for _, a := range got {
				if a.Outpaced > 0 {
					raceCancel()
					return
				}
			}
			if first {
				for _, a := range got {
					if a.ended() {
						raceCancel()
						return
					}
				}
			} else if failFast {
				for _, a := range got {
					if a.failed() {
						raceCancel()
						return
					}
				}
			}
		}()
		go func() {
			defer wg.Done()
			got := waitForWaitFiles(raceCtx, w.dir, w.run, waitWaited, first, failFast, w.shouldUpgrade)
			files = got
			if got.upgrade {
				raceCancel()
				return
			}
			if first && len(got.hits) > 0 { // Heavy can still win where no wait counts any more.
				raceCancel()
				return
			}
			if failFast {
				if got.broken {
					raceCancel()
					return
				}
				for _, hit := range got.hits {
					if hit.res.failed() {
						raceCancel()
						return
					}
				}
			}
		}()
		wg.Wait()
		raceCancel()
		if ctx.Err() != nil {
			return waitOutcome{}
		}
		if heavyUpgrade || files.upgrade {
			return waitOutcome{Upgrade: true}
		}
		if ctx.Err() == nil {
			// When one side ended early, capture a quick snapshot of the other
			// side so every still-open or already-ended handle is reported cleanly.
			needHeavySnap := len(heavyResults) < len(heavyWaited)
			if !needHeavySnap {
				for _, m := range heavyWaited {
					if _, ok := heavyResults[m.Handle]; !ok {
						needHeavySnap = true
						break
					}
				}
			}
			if needHeavySnap {
				if snap := w.slice(ctx, heavyWaited, false, time.Second); len(snap) > 0 {
					if heavyResults == nil {
						heavyResults = make(map[string]heavyAnswer, len(snap))
					}
					for handle, ans := range snap {
						if prev, ok := heavyResults[handle]; !ok || !prev.ended() {
							heavyResults[handle] = ans
						}
					}
				}
			}
			if files.hits == nil && files.gone == nil {
				files = snapshotWaitFiles(ctx, w.dir, w.run, waitWaited)
			}
		}
	} else {
		if len(heavyWaited) > 0 {
			heavyResults, heavyUpgrade = w.waitForEnds(ctx, heavyWaited, first, failFast)
			if heavyUpgrade {
				return waitOutcome{Upgrade: true}
			}
		}
		if ctx.Err() == nil && len(waitWaited) > 0 {
			files = waitForWaitFiles(ctx, w.dir, w.run, waitWaited, first, failFast, w.shouldUpgrade)
			if files.upgrade {
				return waitOutcome{Upgrade: true}
			}
		}
	}
	if ctx.Err() != nil {
		return waitOutcome{}
	}
	outcome := waitOutcome{Results: files.hits, Gone: files.gone}
	for _, m := range waited {
		if m.Kind == RunnerWait {
			if hit, ok := files.hits[m.Handle]; ok {
				outcome.Lines = append(outcome.Lines, waitResultSummary(m.Handle, hit.res, true, false))
				if hit.res.failed() {
					outcome.Failed = true
					outcome.FailedHandles = append(outcome.FailedHandles, memberHandleToken(m))
				}
			} else if err, gone := files.gone[m.Handle]; gone {
				outcome.Lines = append(outcome.Lines, goneSummary(m.Handle, err))
			} else {
				outcome.Open = append(outcome.Open, m)
				outcome.Lines = append(outcome.Lines, waitResultSummary(m.Handle, parsedWaitResult{}, false, false))
			}
			continue
		}
		if a, ok := heavyResults[m.Handle]; ok {
			if a.Outpaced > 0 && !outcome.Outpaced {
				w.warning = &queueWarning{Handle: m.Handle, Part: a.Outpaced}
				outcome.Outpaced = true
				if w.hub == nil {
					why, cancel := context.WithTimeout(ctx, 10*time.Second)
					code, words, _ := w.run(why, w.dir, "heavy", "why", fmt.Sprint(a.Outpaced))
					cancel()
					a.Detail = fmt.Sprintf("Newer jobs passed this one. heavy why %d", a.Outpaced)
					if code == 0 {
						a.Detail += "\n" + strings.TrimSpace(words)
					}
				}
			}
			outcome.Lines = append(outcome.Lines, a.summary(false))
			if a.ended() {
				outcome.NonWaitEnded = true
				if a.failed() {
					outcome.Failed = true
					outcome.FailedHandles = append(outcome.FailedHandles, memberHandleToken(m))
				}
			}
			if !a.ended() || a.Verdict == "stalled" {
				outcome.Open = append(outcome.Open, m)
			}
		} else {
			outcome.Open = append(outcome.Open, m)
			outcome.Lines = append(outcome.Lines, fmt.Sprintf("heavy job #%s still going", m.Handle))
		}
	}
	outcome.GaveUp = files.broken && !(first && (outcome.NonWaitEnded || len(files.hits) > 0))
	if outcome.GaveUp {
		outcome.Lines = append(outcome.Lines, "You are woken for the wait that can't be followed. What still waits above is followed no longer: park on it again if you need it.")
	} else if len(waited) > 0 && len(files.gone) == len(waited) {
		outcome.Lines = append(outcome.Lines, "Every wait you parked on was withdrawn, so nothing is left to wait for.")
	}
	if len(optional) > 0 {
		var optHeavy []jobs.WaitMember
		for _, m := range optional {
			if m.Kind != RunnerWait {
				optHeavy = append(optHeavy, m)
			}
		}
		var heavyOpt map[string]heavyAnswer
		if len(optHeavy) > 0 {
			heavyOpt = w.slice(ctx, optHeavy, false, time.Second)
		}
		for _, m := range optional {
			if m.Kind == RunnerWait {
				rev, res, ended, err := pollWaitMemberWithWriter(ctx, w.dir, w.run, m, false)
				if err != nil {
					outcome.Lines = append(outcome.Lines, goneSummary(m.Handle, err))
					continue
				}
				if ended {
					if outcome.Results == nil {
						outcome.Results = make(map[string]waitPollHit)
					}
					outcome.Results[m.Handle] = waitPollHit{rev: rev, res: res}
				} else {
					outcome.OpenOptional = append(outcome.OpenOptional, m)
				}
				outcome.Lines = append(outcome.Lines, waitResultSummary(m.Handle, res, ended, true))
				continue
			}
			if a, ok := heavyOpt[m.Handle]; ok {
				outcome.Lines = append(outcome.Lines, a.summary(true))
				if !a.ended() {
					outcome.OpenOptional = append(outcome.OpenOptional, m)
				}
			} else {
				outcome.OpenOptional = append(outcome.OpenOptional, m)
			}
		}
	}
	return outcome
}

// snapshotWaitFiles polls each wait folder once without blocking.
func snapshotWaitFiles(ctx context.Context, dir string, run func(context.Context, string, string, ...string) (int, string, string), pending []jobs.WaitMember) waitFilesSeen {
	seen := waitFilesSeen{hits: make(map[string]waitPollHit, len(pending)), gone: make(map[string]error)}
	for _, m := range pending {
		rev, res, ended, err := pollWaitMemberWithWriter(ctx, dir, run, m, false)
		if err != nil {
			seen.gone[m.Handle] = err
			if !errors.Is(err, errWaitWithdrawn) {
				seen.broken = true
			}
			continue
		}
		if ended {
			seen.hits[m.Handle] = waitPollHit{rev: rev, res: res}
		}
	}
	return seen
}

// waitFilesSeen is what the wait folders of a set came to: settled results, and
// the folders that no longer count with the reason. broken says one of those is
// unreadable or its writer is gone, not withdrawn, and holds the set up.
type waitFilesSeen struct {
	hits    map[string]waitPollHit
	gone    map[string]error
	broken  bool
	upgrade bool
}

// waitForWaitFiles waits until every member that counts (all), any failed
// member (failFast, state "never"), or any member (first) has a non-withdrawn
// result for its wait.json's current revision simultaneously. A withdrawn wait
// stops counting and the rest go on; with none left it returns. A folder that
// cannot be read or whose declared writer is gone may never settle, so with all
// it ends the wait, and with first once nothing else is left.
func waitForWaitFiles(ctx context.Context, dir string, run func(context.Context, string, string, ...string) (int, string, string), pending []jobs.WaitMember, first, failFast bool, shouldUpgrade func() bool) waitFilesSeen {
	lastUpgrade := time.Now()
	var lastExternal time.Time
	for {
		if shouldUpgrade != nil && time.Since(lastUpgrade) >= upgradeCheckInterval {
			lastUpgrade = time.Now()
			if shouldUpgrade() {
				return waitFilesSeen{upgrade: true}
			}
		}
		checkExternal := lastExternal.IsZero() || time.Since(lastExternal) >= writerCheckInterval
		if checkExternal {
			lastExternal = time.Now()
		}
		seen := waitFilesSeen{hits: make(map[string]waitPollHit, len(pending)), gone: make(map[string]error)}
		unreadable := false
		anyFailed := false
		for _, m := range pending {
			rev, res, ended, err := pollWaitMemberWithWriter(ctx, dir, run, m, checkExternal)
			if err != nil {
				seen.gone[m.Handle] = err
				unreadable = unreadable || !errors.Is(err, errWaitWithdrawn)
				continue
			}
			if ended {
				seen.hits[m.Handle] = waitPollHit{rev: rev, res: res}
				if res.failed() {
					anyFailed = true
				}
				if first {
					if shouldUpgrade != nil && shouldUpgrade() {
						return waitFilesSeen{upgrade: true}
					}
					return seen
				}
			}
		}
		if unreadable && !first || len(seen.gone) == len(pending) {
			if shouldUpgrade != nil && shouldUpgrade() {
				return waitFilesSeen{upgrade: true}
			}
			seen.broken = unreadable
			return seen
		}
		if failFast && anyFailed {
			if shouldUpgrade != nil && shouldUpgrade() {
				return waitFilesSeen{upgrade: true}
			}
			return seen
		}
		if !first && len(seen.hits)+len(seen.gone) == len(pending) {
			if shouldUpgrade != nil && shouldUpgrade() {
				return waitFilesSeen{upgrade: true}
			}
			return seen
		}
		select {
		case <-ctx.Done():
			return waitFilesSeen{}
		case <-time.After(waitPollEvery()):
		}
	}
}

func (w *heavyWaiter) waitForEnds(ctx context.Context, pending []jobs.WaitMember, first, failFast bool) (map[string]heavyAnswer, bool) {
	results := make(map[string]heavyAnswer)
	// What has ended already is known at once. A slice for all of them says nothing until its time is up.
	longest, after := time.Second, heavySliceDuration
	if w.hub != nil { // It answers with each end, and holds one client however long this waits.
		longest, after = hubLongest, hubLongest
	}
	for len(pending) > 0 {
		answers := w.slice(ctx, pending, first, longest)
		longest = after
		if w.shouldUpgrade != nil && w.shouldUpgrade() {
			return results, true
		}
		var remaining []jobs.WaitMember
		outpaced, anyFailed := false, false

		for _, m := range pending {
			a, ok := answers[m.Handle]
			if ok && !a.ended() && w.warning != nil && w.warning.Handle == m.Handle {
				a.Verdict, a.Outpaced = "stalled", w.warning.Part
			}
			if ok {
				results[m.Handle] = a
				if a.Outpaced > 0 {
					outpaced = true
				}
			}
			if a.failed() {
				anyFailed = true
			}
			if !a.ended() {
				remaining = append(remaining, m)
			}
		}
		if outpaced || len(remaining) == 0 || first && len(remaining) < len(pending) || failFast && anyFailed {
			break
		}
		pending = remaining
		select {
		case <-ctx.Done():
			return results, false
		case <-time.After(time.Second):
		}
		if w.shouldUpgrade != nil && w.shouldUpgrade() {
			return results, true
		}
	}
	return results, false
}
