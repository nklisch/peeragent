package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/nklisch/peeragent/internal/app"
	"github.com/nklisch/peeragent/internal/input"
	"github.com/nklisch/peeragent/internal/jobs"
	"github.com/nklisch/peeragent/internal/result"
)

// runTurnCommand runs job, list, park, finish and wait.
func runTurnCommand(ctx context.Context, req input.Request) error {
	turn := req.Turn
	switch turn.Command {
	case "job":
		res, err := applicationService.JobRecord(ctx, app.JobRequest{CWD: turn.CWD, JobID: turn.JobID})
		if err != nil {
			return err
		}
		if err := writeResult(req, res); err != nil {
			return err
		}
		if res.Status == result.StatusNotFound {
			return exitStatus(4)
		}
		if !req.JSON {
			printTurn(os.Stdout, res)
		}
		return nil
	case "list":
		if turn.Query {
			return listQuery(req)
		}
		var records []result.JobStatus
		var err error
		switch {
		case turn.Session != "":
			records, err = applicationService.SessionJobs(ctx, turn.Session)
		case turn.Checkout != "":
			records, err = applicationService.ListJobs(ctx, turn.Checkout, false)
		default:
			var open []result.Result
			if open, err = applicationService.OpenContinuations(ctx); err != nil {
				return err
			}
			return writeTurnResults(req, open)
		}
		if err != nil {
			return err
		}
		if req.JSON {
			return writeJSONLines(records)
		}
		_, err = fmt.Fprint(os.Stdout, result.FormatJobStatuses(records))
		return err
	case "park":
		return park(ctx, req)
	case "finish":
		store, id, err := currentJob()
		if err != nil {
			return fmt.Errorf("finish records the report of the running peer turn: %w", err)
		}
		receipt, err := applicationService.Finish(store, id, turn.Report)
		if err != nil {
			return err
		}
		if req.JSON {
			return json.NewEncoder(os.Stdout).Encode(receipt)
		}
		fmt.Printf("peeragent: job %s finishes with its %s report (%s, %d bytes); end your turn now\n", id, receipt.Report.Kind, receipt.Report.Path, len(receipt.Report.Text))
		if receipt.Dropped > 0 {
			fmt.Printf("peeragent: the %d handle(s) this turn parked on are dropped: a turn either parks or finishes\n", receipt.Dropped)
		}
		return nil
	case "wait":
		return follow(ctx, req)
	}
	return &usageError{}
}

func park(ctx context.Context, req input.Request) error {
	turn := req.Turn
	parkReq := app.ParkRequest{Handles: turn.Handles, Optional: turn.Optional, First: turn.First, All: turn.All}
	if turn.JobID != "" {
		parkReq.Store, parkReq.JobID, parkReq.Follower = jobs.NewStore(turn.CWD), turn.JobID, true
	} else {
		store, id, err := currentJob()
		if err != nil {
			return fmt.Errorf("park registers what the running peer turn waits on (a follower adds to a suspended turn with --job JOB): %w", err)
		}
		parkReq.Store, parkReq.JobID = store, id
	}
	receipt, err := applicationService.Park(ctx, parkReq)
	if err != nil {
		return err
	}
	if req.JSON {
		return json.NewEncoder(os.Stdout).Encode(receipt)
	}
	for _, member := range receipt.Members {
		state := member.State
		if member.Ended {
			state += ", already ended: counts at once"
		}
		required := ""
		if !member.Required {
			required = " (optional)"
		}
		fmt.Printf("parked: %s %s%s (%s)\n", member.Kind, member.Handle, required, state)
	}
	if receipt.Sealed {
		fmt.Printf("peeragent: job %s's wait set now holds %d handle(s) (%s); its follower resumes it once when they end\n", receipt.JobID, len(receipt.Members), receipt.Mode)
		return nil
	}
	switch receipt.Mode {
	case jobs.WaitFirst:
		fmt.Printf("peeragent: this turn waits on %d handle(s) (%s). End your turn now: peeragent resumes you once the first ends, with their results.\n", len(receipt.Members), receipt.Mode)
	case jobs.WaitEvery:
		fmt.Printf("peeragent: this turn waits on %d handle(s) (%s). End your turn now: peeragent resumes you once they all end, with their results.\n", len(receipt.Members), receipt.Mode)
	default:
		fmt.Printf("peeragent: this turn waits on %d handle(s) (%s). End your turn now: peeragent resumes you at the first failure or once they all end, with their results.\n", len(receipt.Members), receipt.Mode)
	}
	if receipt.Ended == len(receipt.Members) {
		fmt.Println("peeragent: every one has already ended: read their results now and carry on instead of ending your turn.")
	} else if receipt.Mode == jobs.WaitAll && receipt.Failed > 0 {
		fmt.Println("peeragent: a required handle has already failed: read its result now instead of parking on it.")
	}
	return nil
}

func follow(ctx context.Context, req input.Request) error {
	turn := req.Turn
	var mu sync.Mutex
	say := func(line string) {
		mu.Lock()
		defer mu.Unlock()
		fmt.Fprintln(os.Stderr, line)
	}
	if !turn.Parked {
		upgrader := app.NewFollowerUpgrade(os.Args[0])
		var (
			res  result.Result
			code int
			err  error
		)
		for {
			res, code, err = applicationService.Follow(ctx, app.WaitRequest{
				JobID:         turn.JobID,
				CWD:           turn.CWD,
				FreshIn:       turn.FreshIn,
				Say:           say,
				ShouldUpgrade: upgrader.Needed,
			})
			if !errors.Is(err, app.ErrFollowerUpgrade) {
				break
			}
			if target, ok := upgrader.Target(); ok {
				say(fmt.Sprintf("peeragent wait: switching job %s to new release at %s", turn.JobID, target))
				if execErr := upgrader.Reexec(os.Args, os.Environ()); execErr != nil {
					say("peeragent wait: re-exec failed, continuing on current release: " + execErr.Error())
				}
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Second):
			}
		}
		if err != nil {
			say("peeragent wait: " + err.Error())
		}
		if res.Metadata.JobID != "" || res.Status != "" {
			if writeErr := writeResult(req, res); writeErr != nil {
				return writeErr
			}
			if !req.JSON {
				printTurn(os.Stdout, res)
			}
		}
		if code != 0 {
			return exitStatus(code)
		}
		return nil
	}
	open, err := applicationService.OpenContinuations(ctx)
	if err != nil {
		return err
	}
	if len(open) == 0 {
		say("peeragent wait --parked: no suspended turn waits for a follower")
		return nil
	}
	var wg sync.WaitGroup
	worst := 0
	for _, each := range open {
		wg.Add(1)
		go func(id, cwd string) {
			defer wg.Done()
			res, code, err := applicationService.Follow(ctx, app.WaitRequest{JobID: id, CWD: cwd, Say: say})
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				fmt.Fprintln(os.Stderr, "peeragent wait: "+err.Error())
			}
			if encoded, encodeErr := result.FormatJSON(res); encodeErr == nil {
				fmt.Fprintln(os.Stdout, string(encoded))
			}
			if code > worst {
				worst = code
			}
		}(each.Metadata.JobID, each.Metadata.CWD)
	}
	wg.Wait()
	if worst != 0 {
		return exitStatus(worst)
	}
	return nil
}

// followJobService runs inside the per-job systemd user service started for a
// launch with a declared report (--returns). Reaching any terminal hand-off
// (finished, failed, canceled, limited or unfinished) completes the service's
// work and exits 0 so systemd does not accumulate failed follower units.
func followJobService(ctx context.Context, req input.Request) error {
	unit := app.FollowerUnitName(req.FollowJobID)
	var mu sync.Mutex
	say := func(line string) {
		mu.Lock()
		defer mu.Unlock()
		fmt.Fprintln(os.Stderr, line)
	}
	upgrader := app.NewFollowerUpgrade(os.Args[0])
	if err := app.TakeParkedFollower(req.FollowJobID); err != nil {
		say("peeragent follower: could not take back the shared follower's note: " + err.Error())
	}
	var (
		res  result.Result
		code int
		err  error
	)
	for {
		res, code, err = applicationService.Follow(ctx, app.WaitRequest{
			JobID:         req.FollowJobID,
			CWD:           req.CWD,
			ServiceUnit:   unit,
			Say:           say,
			ShouldUpgrade: upgrader.Needed,
			Park: func(turnID, cwd string) error {
				return applicationService.ParkFollower(req.FollowJobID, req.CWD, turnID, cwd)
			},
		})
		if errors.Is(err, app.ErrFollowerParked) {
			return nil
		}
		if !errors.Is(err, app.ErrFollowerUpgrade) {
			break
		}
		if target, ok := upgrader.Target(); ok {
			say(fmt.Sprintf("peeragent follower: switching job %s to new release at %s", req.FollowJobID, target))
			if execErr := upgrader.Reexec(os.Args, os.Environ()); execErr != nil {
				say("peeragent follower: re-exec failed, continuing on current release: " + execErr.Error())
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
	if err != nil {
		say("peeragent follower: " + err.Error())
		if code != 0 {
			return exitStatus(code)
		}
		return err
	}
	endKind := string(res.Status)
	if res.TurnEnd != nil && res.TurnEnd.Kind != "" {
		endKind = res.TurnEnd.Kind
	}
	say(fmt.Sprintf("peeragent follower: job %s reached %s (final turn %s)", req.FollowJobID, endKind, res.Metadata.JobID))
	return nil
}

// waitForParkedFollowers runs the one service that waits for every job whose
// own follower has nothing to do.
func waitForParkedFollowers(ctx context.Context) error {
	var mu sync.Mutex
	say := func(line string) {
		mu.Lock()
		defer mu.Unlock()
		fmt.Fprintln(os.Stderr, time.Now().Format("Jan 2 15:04:05 ")+line)
	}
	upgrader := app.NewFollowerUpgrade(os.Args[0])
	for {
		err := applicationService.WaitForParked(ctx, say, upgrader.Needed)
		if !errors.Is(err, app.ErrFollowerUpgrade) {
			return err
		}
		if execErr := upgrader.Reexec(os.Args, os.Environ()); execErr != nil {
			say("re-exec failed, continuing on current release: " + execErr.Error())
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

func writeTurnResults(req input.Request, results []result.Result) error {
	for _, res := range results {
		if req.JSON {
			encoded, err := result.FormatJSON(res)
			if err != nil {
				return err
			}
			fmt.Fprintln(os.Stdout, string(encoded))
			continue
		}
		if res.Resume != nil && res.Resume.Failed != "" {
			fmt.Printf("%s resume failed (%s) in %s: %s\n", res.Metadata.JobID, res.Resume.Job, res.Metadata.CWD, res.Resume.Failed)
			continue
		}
		fmt.Printf("%s suspended on %s (%s), in %s; %s\n", res.Metadata.JobID, membersText(res.TurnEnd), res.TurnEnd.WaitSet.Mode, res.Metadata.CWD, followersText(res))
	}
	return nil
}

// followersText says who will resume a parked turn. A follower of a release
// before v0.42.11 leaves no note, so none noted is not nobody.
func followersText(res result.Result) string {
	if res.Followers == nil || len(*res.Followers) == 0 {
		return "no follower recorded: peeragent wait " + res.Metadata.JobID + " goes on with it, peeragent --cancel " + res.Metadata.JobID + " ends it"
	}
	var parts []string
	for _, f := range *res.Followers {
		who := fmt.Sprintf("process %d", f.PID)
		if f.Unit != "" {
			who = f.Unit + " (" + who + ")"
		} else if f.Session != "" {
			who = f.Session + " (" + who + ")"
		}
		parts = append(parts, who+" since "+f.Since.Local().Format("Jan 2 15:04"))
	}
	return "followed by " + strings.Join(parts, ", ")
}

func membersText(end *jobs.TurnEnd) string {
	if end == nil || end.WaitSet == nil {
		return "nothing"
	}
	var parts []string
	for _, member := range end.WaitSet.Members {
		parts = append(parts, member.Kind+" "+member.Handle)
	}
	return strings.Join(parts, ", ")
}

// printTurn adds a turn's end to a text result: how it ended, its report's
// head, and what it parked on.
func printTurn(out *os.File, res result.Result) {
	end := res.TurnEnd
	if end == nil {
		if res.WaitSet != nil {
			fmt.Fprintf(out, "Parked so far: %s (%s)\n", membersText(&jobs.TurnEnd{WaitSet: res.WaitSet}), res.WaitSet.Mode)
		}
		return
	}
	if end.Reason != "" {
		fmt.Fprintf(out, "Turn end: %s: %s\n", end.Kind, end.Reason)
	} else {
		fmt.Fprintf(out, "Turn end: %s\n", end.Kind)
	}
	if end.LiveUnknown {
		fmt.Fprintln(out, "Live jobs: unknown, heavy did not answer when the turn ended")
	}
	if end.Kind == jobs.TurnSuspended {
		fmt.Fprintf(out, "Waits on: %s (%s)\n", membersText(end), end.WaitSet.Mode)
	}
	for _, live := range end.Unwatched {
		fmt.Fprintf(out, "Left live outside its wait set: %s %s (%s)\n", live.Kind, live.Job, live.State)
	}
	if res.Resume != nil && res.Resume.Failed != "" {
		fmt.Fprintf(out, "Resume failed (job %s): %s\n", res.Resume.Job, res.Resume.Failed)
	} else if res.Resume != nil {
		fmt.Fprintf(out, "Resumed as: job %s\n", res.Resume.Job)
	}
	if end.Report != nil {
		fmt.Fprintf(out, "Report (%s, %s):\n%s\n", end.Report.Kind, end.Report.Path, jobs.TrimmedReport(end.Report.Text, 2000))
	}
}

// listQuery answers a scoped list. The envelope is one object even with no
// rows; JSON lines keep their rows on stdout and put the coverage on stderr.
// Incomplete coverage exits 3 after printing what was found.
func listQuery(req input.Request) error {
	turn := req.Turn
	env, err := applicationService.QueryJobs(app.JobQuery{Repo: turn.Repo, Checkouts: turn.Checkouts, RecordRoots: turn.RecordRoots,
		Session: turn.Session, Active: turn.Active, Live: turn.Live, Snapshot: turn.Snapshot, Since: turn.Since, Progress: turn.Progress})
	if err != nil {
		return err
	}
	switch {
	case !req.JSON:
		if _, err := fmt.Fprint(os.Stdout, app.FormatQueryText(env)); err != nil {
			return err
		}
	case turn.Envelope:
		if err := json.NewEncoder(os.Stdout).Encode(env); err != nil {
			return err
		}
	default:
		enc := json.NewEncoder(os.Stdout)
		for _, row := range env.Rows {
			if err := enc.Encode(row); err != nil {
				return err
			}
		}
		fmt.Fprintln(os.Stderr, app.CoverageLine(env))
	}
	if !env.Coverage.Complete {
		return exitStatus(3)
	}
	return nil
}
