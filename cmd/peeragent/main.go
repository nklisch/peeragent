package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/nklisch/peeragent/internal/app"
	"github.com/nklisch/peeragent/internal/claudepool"
	"github.com/nklisch/peeragent/internal/executil"
	"github.com/nklisch/peeragent/internal/input"
	"github.com/nklisch/peeragent/internal/jobs"
	"github.com/nklisch/peeragent/internal/result"
	"github.com/nklisch/peeragent/internal/version"
)

var applicationService = app.NewService(app.Options{})

const jobWaitInterval = 500 * time.Millisecond

func main() {
	if handled, err := claudepool.LoginBrowser(os.Args[1:]); handled {
		if err != nil {
			os.Exit(1)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "mcp" {
		if err := printUnreadNotice(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Fprintln(os.Stderr, "peeragent MCP mode is not supported; invoke the bundled peer skill instead")
		os.Exit(2)
	}
	if err := run(os.Args[1:]); err != nil {
		var usage *usageError
		if errors.As(err, &usage) {
			os.Exit(2)
		}
		var status exitStatus
		if errors.As(err, &status) {
			os.Exit(int(status))
		}
		fmt.Fprintln(os.Stderr, err)
		if os.Args[1] == "--start-resume" && errors.Is(err, jobs.ErrLockBusy) {
			os.Exit(app.LockBusyExit)
		}
		os.Exit(1)
	}
}

type usageError struct{}

// exitStatus ends the command with its code after the result was printed in
// full; main prints nothing more for it.
type exitStatus int

func (e exitStatus) Error() string { return fmt.Sprintf("exit status %d", int(e)) }

func (*usageError) Error() string { return "invalid command; see --help" }

const usageText = `peeragent — delegate a task pass to another local coding assistant.

Usage:
  peeragent image [--agent codex|gemini] --out FILE [--async] [--ref FILE]...
                  [--shape square|wide|tall] [--largest] [--transparent] [--check TEXT]...
                  (TEXT | --prompt-file F)
  peeragent --agent <agent> --model <model> [flags] <task text>
  peeragent --agent <agent> --model <model> --prompt-file <path> [flags]
  peeragent --jobs [--cwd DIR] [--all] [--json | --text]
  peeragent --version
  peeragent job <job-id> [--cwd DIR] [--json | --text]
                                  One job by id: its result with its turn's end (suspended
                                  with its wait set, finished with its report, canceled,
                                  limited or failed), its resume and the turn it resumes.
  peeragent list (--session S | --checkout DIR | --parked) [--json | --text]
                                  A session's jobs wherever they ran, one checkout's, or the
                                  suspended turns no follower has resumed yet.
  peeragent list [--repo DIR] [--checkout DIR]... [--record-root DIR]... [--session S]
                 [--snapshot | --live] [--active] [--since DUR] [--envelope] [--json | --text]
                                  A scoped query that takes no lock and writes nothing:
                                  --snapshot is the dated index with every running worker
                                  checked now; --live --active inspects candidates and
                                  unindexed names; --live discovers every requested store.
                                  --repo spans the repository's live and removed checkouts
                                  and implies --envelope: one object with scope, coverage,
                                  typed errors and rows (record_dir on physical rows).
                                  Incomplete coverage exits 3 after printing.
  peeragent park <handle>... [--first | --all] [--optional <handle>]...
                                  Inside a peer turn: register what this turn waits on, then
                                  end the turn; it is resumed once at the first required
                                  failure (a heavy job ending other than 0 or lost, or a
                                  wait:FOLDER with "never") or when all required handles end.
                                  A handle is heavy's (heavy:JOB_ID, a job number, exit file
                                  or pid:PID) or wait:FOLDER (a folder with wait.json and
                                  <revision>/result). One already ended counts at once.
                                  --all waits for every required handle even after a failure.
                                  --first resumes at the first to end.
  peeragent park --job <job-id> <handle>...
                                  A follower adds live jobs or waits a suspended turn left
                                  outside its wait set before the resume.
  peeragent finish --report <file>
                                  Inside a peer turn: hand back this report, of the kind the
                                  launch declared with --returns; drops any wait set.
  peeragent wait <job-id> [--fresh-in DIR] | wait --parked
                                  Follow a job to its hand-off: each suspended turn is resumed
                                  once when its wait set ends. Jobs launched with --returns are
                                  followed by a per-job user service from launch to report, and
                                  peeragent wait only listens beside it. Exits 0 finished, 1
                                  failed, canceled, limited or unfinished (no declared report,
                                  or jobs it submitted still run), 4 a resume could not start
                                  (a removed folder: --fresh-in DIR continues it as a new
                                  conversation there with its task and pending mail).
  peeragent sessions [--json | --text]
                                  List live registered Claude Code orchestrators by name
                                  with when each was last seen (never prints tokens).
  peeragent say [--to NAME] [--as NAME] ["<text>"] [--prompt-file <path>]  (2,000 characters maximum)
                                  Inside a peer job: message the launcher, or any
                                  registered Claude session with --to NAME. Outside a
                                  peer job: pass both --to NAME and --as SENDER.
  peeragent tell <job-id> [--cwd DIR] ['<text>'] [--prompt-file <path>]
  peeragent tell --as NAME ['<text>'] [--prompt-file <path>]
                                  Send a message to a running job (or queue it on a
                                  finished job with a session for its next --resume),
                                  or queue a reply in a standalone agent's --as mailbox.
  peeragent inbox [--as NAME]
  peeragent messages (<job-id> [--cwd DIR] | --as NAME) [--json | --text]
  peeragent --result|--wait|--cancel <job-id> [flags]
  peeragent --resume-unread <job-id> [--cwd DIR] [launch flags]
  peeragent --status|--wait-any <job-id>... [flags]
  peeragent agy-pool add|login|test|status|plan|enable|disable|priority|remove ...
                                  Antigravity accounts Gemini jobs rotate across
                                  (peeragent agy-pool for its usage).
  peeragent codex-pool add|login|test|status|plan|enable|disable|priority|remove ...
                                  Codex accounts Codex jobs rotate across
                                  (peeragent codex-pool for its usage).
  claude-pool status [--json]     Show Claude usage and model routes.
  claude-pool open ACCOUNT        Open claude.ai's usage page in this account's own browser profile.
  claude-pool open --with-resets  Work down accounts with saved resets, one browser window at a time.
  claude-pool renewal ...         Manage private Claude subscription renewal dates.
  claude-pool --help              Manage the optional local Claude gateway.
  peeragent catalog repair|forget Job record maintenance
                                  (peeragent catalog --help).

Flags:
  --agent <codex|claude|gemini|zai>
                                  Target assistant. A new job names both --agent
                                  and --model (there is no default); --resume
                                  keeps the earlier job's.
  --model <name>                  Model (codex: astra|luna|terra|sol,
                                  sol selects gpt-6.2-sol, astra selects
                                  gpt-6.3-astra flagship; claude: fable|sonnet|opus|haiku;
                                  gemini: neon|carbon|opus-5.5 (gemini-4-neon|gemini-4-carbon|
                                  claude-opus-5-5, Opus 5.5 through Antigravity);
                                  zai: glm-5.2 only).
  --effort <low|medium|high|xhigh>
                                  Reasoning effort (codex luna/terra default xhigh,
                                  other codex models default high; accepts all four;
                                  gemini default high, neon accepts low|medium|high|xhigh,
                                  carbon and opus-5.5 accept low|medium|high;
                                  zai default high, accepts medium+;
                                  claude default xhigh, accepts medium|high|xhigh).
  --key <key>                     The caller's key for this launch: a launch under a key
                                  that already started a job returns that job, starting no
                                  second turn.
  --returns <kind>                The kind of report the turn hands back with finish
                                  --report (one word, such as handoff).
  --profile <name>                Codex profile override.
  --account <name>                Gemini or Codex: run on this account of the
                                  account pool and no other.
  --resume <job-id|agent-session> Continue a peeragent job or known agent session.
                                  A job ID selects its recorded agent, model and account.
                                  Conflicting --agent or --model values are refused.
                                  A session ID uses the latest model unless overridden.
                                  Both keep the latest effort unless overridden and
                                  use its recorded directory unless --cwd is set.
                                  Delivers unread session messages after the prompt.
  --no-preamble                   Send task text without the standard execution/messaging preamble.
  --keep-terminal-env             Retain inherited terminal-control variables (default strips them).
  --if-idle                       With --resume: refuse a session whose last turn still runs
                                  or is parked, so that a new task never takes a turn over.
  --allow-concurrent-session       Allow another job to write the same agent session.
  --sandbox                       Request target isolation (Gemini still
                                  auto-approves tools but sandboxes terminals).
  --full-access                   Run without sandboxing (default, including resumes).
  --worktree                      Reserved; returns a clear failure today.
  --cwd <path>                    Override the target or indexed job/session directory.
  --prompt-file <path>            Read task or tell/say message text from a file.
  --async                         Start a background job and return its id.
                                  Add --retry-capacity N for opt-in Codex recovery.
  --retry-capacity <N>            Retry capacity/connection/output-limit/auth stops up to N times; requires --async --agent codex,
                                  including with --resume. Output and auth stops each resume once immediately, sharing N.
  --capacity-backoff <duration>   Delay between capacity retries (default 10m); requires
                                  --async --agent codex, including with --resume.
  --jobs                         List jobs in the selected directory; --json prints JSON Lines (one object per line).
  --all                          With --jobs, include indexed directories and retained metadata.
  --version                      Print the running version.
  --status <job-id>...            One job: existing result; several: JSONL or --text table
                                  (a job that cannot be read reports its error in its row while
                                  the others answer).
  --result <job-id>               Print a job result, or its retained indexed summary.
  --wait <job-id>                 Wait for and print one turn's terminal result, without
                                  resuming it (peeragent wait follows it); exits 5 when the
                                  job ended with messages to it unread.
  --resume-unread <job-id>        Resume a finished job's session (async) with the
                                  messages it never read as its prompt.
  --wait-any <job-id>...          Print the first terminal job; validate all ids first.
  --cancel <job-id> ["why"]       End a background job at its newest turn, running or parked;
                                  a parked turn is never resumed. Any id of the job will do.
  --json | --text                 Output format (default --json); --text takes no value.
  -h, --help                      Show this help.
  --                              Treat all following arguments as task text, including ambiguous command-like text.

Job ids work from any directory through the per-user index. Unknown options and
empty/missing option values are usage errors (exit 2). Text and --prompt-file
combine as positional text, a blank line, then file content (launch, tell, say).
Capacity stops report
capacity_exhausted with agent_session; retries resume that session under one job id.
Multi-job controls accept job-id@directory for unindexed jobs (quote paths with spaces).
A per-job directory wins over --cwd; otherwise --cwd overrides the index.
Wait-any ties use argument order and keep --wait exits (terminal outcomes exit 0,
or 5 when the job ended with messages to it unread).
PEERAGENT_STATE_DIR overrides the user cache directory used for the lookup index.
PEERAGENT_AGY_POOL_DIR overrides where the Antigravity account pool lives.
PEERAGENT_CODEX_POOL_DIR overrides where the Codex account pool lives.
Job metadata survives removed worktrees for 30 days (at most 10,000 entries).
Indexed-only output is marked; --resume can reuse its model/effort with --cwd
pointing at an existing replacement worktree. Single-quote tell messages to
prevent the shell from executing backticks; use --prompt-file for longer text.
`

func isWorkerArgs(args []string) bool {
	if len(args) > 0 && args[0] == "--start-resume" {
		return true
	}
	for _, arg := range args {
		if arg == "--" {
			return false
		}
		if arg == "--job-run" || arg == "--follow-job" || arg == "--follow-parked" {
			return true
		}
	}
	return false
}

func run(args []string) error {
	if len(args) > 0 && args[0] == "--validate-launch" {
		_, err := input.Parse(args[1:], nil, os.Getwd)
		return err
	}
	if !isWorkerArgs(args) {
		_ = app.RegisterCurrentClaudeSession()
	}
	if len(args) > 0 && args[0] == "catalog" {
		return runCatalogCommand(args[1:])
	}
	if (len(args) == 3 || len(args) == 4) && args[0] == "--start-resume" {
		return app.StartResumeWorker(args[1], args[2], args[3:]...)
	}
	return runCommand(context.Background(), args)
}

func runCommand(parent context.Context, args []string) (runErr error) {
	var unreadJobID string
	if len(args) > 0 && args[0] == "--resume-unread" {
		resumed, err := resumeUnreadArgs(parent, args[1:])
		if err != nil {
			return err
		}
		unreadJobID, args = args[1], resumed
	}
	ctx, ensureNotice, err := commandMessaging(parent)
	if err != nil {
		return err
	}
	req, err := parseCommand(args)
	if err == nil && req.Turn != nil && req.Turn.Query {
		// A listing takes no lock, even for the invoking job's notice.
		ensureNotice = observedUnreadNotice()
	}
	if err != nil || !commandReadsCurrentMailbox(req) {
		if noticeErr := ensureNotice(); noticeErr != nil {
			return noticeErr
		}
	}
	defer func() {
		if err := ensureNotice(); err != nil && runErr == nil {
			runErr = err
		}
	}()
	if err != nil && len(args) > 0 && (args[0] == "agy-pool" || args[0] == "codex-pool" || args[0] == "claude-pool") {
		fmt.Fprintln(os.Stderr, err)
		return &usageError{}
	}
	if err != nil {
		if writeErr := writeResult(input.Request{JSON: true}, result.Result{
			Status:       result.StatusRefused,
			Summary:      jobs.ShortenIDs(err.Error()),
			ChangedFiles: []string{},
			Verification: []result.Verification{},
			Metadata: result.Metadata{
				ExitCode: 2,
			},
		}); writeErr != nil {
			return writeErr
		}
		return &usageError{}
	}
	if req.TextFlagHint && !req.Async {
		fmt.Fprintln(os.Stderr, "Hint: --text selects the output format; put prompts after -- or in --prompt-file.")
	}
	if req.Pool != nil {
		return runPoolCommand(ctx, req.Pool)
	}
	if req.Turn != nil {
		if req.Help {
			fmt.Print(usageText)
			return nil
		}
		return runTurnCommand(ctx, req)
	}
	if req.Sessions {
		if req.Help {
			fmt.Print(usageText)
			return nil
		}
		return listSessions(ctx, req)
	}
	if req.MessageCommand != "" {
		return runMessageCommand(ctx, req)
	}
	if req.Help {
		fmt.Print(usageText)
		return nil
	}
	if req.Version {
		fmt.Fprintln(os.Stdout, version.Version)
		return nil
	}
	if req.Jobs {
		return listJobs(ctx, req)
	}
	if req.JobRunID != "" {
		return runAsyncJob(req)
	}
	if req.FollowParked {
		return waitForParkedFollowers(ctx)
	}
	if req.FollowJobID != "" {
		return followJobService(ctx, req)
	}
	if len(req.WaitAnyJobs) > 0 {
		return waitForAnyJobResult(ctx, req)
	}
	if len(req.StatusJobs) > 1 {
		return showMultipleJobStatuses(ctx, req)
	}
	if req.StatusJobID != "" {
		return showJobStatus(ctx, req)
	}
	if req.ResultJobID != "" {
		return showJobResult(ctx, req)
	}
	if req.WaitJobID != "" {
		return waitForJobResult(ctx, req)
	}
	if req.CancelJobID != "" {
		return cancelJob(ctx, req)
	}
	if req.Async {
		return launchAsync(ctx, req, unreadJobID)
	}
	if req.Worktree {
		if err := writeResult(req, result.Result{
			Status:       result.StatusRefused,
			Summary:      "worktree mode is recognized but not implemented yet",
			ChangedFiles: []string{},
			Verification: []result.Verification{},
			Metadata: result.Metadata{
				CWD:          req.CWD,
				Agent:        agentID(req),
				Access:       accessMode(req),
				Profile:      req.Profile,
				Effort:       req.Effort,
				Model:        req.Model,
				AgentSession: req.Resume,
				ExitCode:     2,
			},
		}); err != nil {
			return err
		}
		os.Exit(1)
	}

	// Use the same tracked worker for blocking and detached launches, so every
	// launch has a job id and session protection uses one process/PID contract.
	res, worker, err := applicationService.LaunchBlocking(ctx, delegationFromRequest(req))
	if err != nil {
		if writeErr := writeResult(req, res); writeErr != nil {
			return writeErr
		}
		if res.Metadata.ExitCode == 2 {
			return &usageError{}
		}
		return err
	}
	if !req.JSON {
		fmt.Fprintf(os.Stderr, "Job: %s\n", res.Metadata.JobID)
	}
	var terminal result.Result
	if res.KeyReused {
		// The key's job belongs to the call that started it, so there is no worker here to wait for.
		terminal, err = waitForTerminalResult(ctx, req.CWD, res.Metadata.JobID)
		terminal.KeyReused = true
	} else {
		terminal, err = waitForBlockingWorker(ctx, req, res.Metadata.JobID, worker)
	}
	if err != nil {
		return err
	}
	if err := writeResult(req, terminal); err != nil {
		return err
	}
	if terminal.Status != result.StatusSuccess {
		os.Exit(1)
	}
	return nil
}

// Watch persisted completion and the owned worker together. An exited worker
// cannot leave the caller polling forever for a result it will never write.
func waitForBlockingWorker(ctx context.Context, req input.Request, id string, worker app.JobWorker) (result.Result, error) {
	type workerExit struct {
		code int
		err  error
	}
	exited := make(chan workerExit, 1)
	go func() { code, err := worker.Wait(); exited <- workerExit{code, err} }()
	request := app.JobRequest{CWD: req.CWD, JobID: id}
	ticker := time.NewTicker(jobWaitInterval)
	defer ticker.Stop()
	finish := func(exit workerExit) (result.Result, error) {
		return applicationService.WorkerExited(ctx, request, exit.code, exit.err)
	}
	for {
		res, err := applicationService.PollOwnedJobResult(ctx, request)
		if err != nil {
			return result.Result{}, err
		}
		if res.Status != result.StatusRunning {
			// A terminal write can precede worker exit; keep ownership until collected.
			return finish(<-exited)
		}
		select {
		case exit := <-exited:
			return finish(exit)
		case <-ticker.C:
		}
	}
}

func launchAsync(ctx context.Context, req input.Request, unreadJobID string) error {
	delegation := delegationFromRequest(req)
	delegation.UnreadJobID = unreadJobID
	res, err := applicationService.Launch(ctx, delegation)
	if !req.JSON && res.Metadata.JobID != "" {
		fmt.Fprintf(os.Stdout, "job %s\n", res.Metadata.JobID)
		if res.Metadata.RecordWarning != "" {
			fmt.Fprintln(os.Stderr, "peeragent: "+res.Metadata.RecordWarning)
		}
	}
	if writeErr := writeResult(req, res); writeErr != nil {
		return writeErr
	}
	if req.TextFlagHint {
		fmt.Fprintln(os.Stderr, "Hint: --text selects the output format; put prompts after -- or in --prompt-file.")
	}
	if err != nil {
		if res.Metadata.ExitCode == 2 || res.Status == result.StatusRefused {
			return &usageError{} // Said above, in full.
		}
		return err
	}
	return nil
}

func jobRequests(refs []input.JobReference) []app.JobRequest {
	requests := make([]app.JobRequest, 0, len(refs))
	for _, ref := range refs {
		requests = append(requests, app.JobRequest{CWD: ref.CWD, JobID: ref.JobID})
	}
	return requests
}

func showMultipleJobStatuses(ctx context.Context, req input.Request) error {
	records, err := applicationService.JobStatuses(ctx, jobRequests(req.StatusJobs))
	if err != nil {
		return err
	}
	if req.JSON {
		return writeJSONLines(records)
	}
	_, err = fmt.Fprint(os.Stdout, result.FormatJobStatuses(records))
	return err
}

func listJobs(ctx context.Context, req input.Request) error {
	records, err := applicationService.ListJobs(ctx, req.CWD, req.All)
	if err != nil {
		return err
	}
	if req.JSON {
		return writeJSONLines(records)
	}
	_, err = fmt.Fprint(os.Stdout, result.FormatJobStatuses(records))
	return err
}

func writeJSONLines(records []result.JobStatus) error {
	bw := bufio.NewWriterSize(os.Stdout, 64*1024)
	encoder := json.NewEncoder(bw)
	for _, record := range records {
		if err := encoder.Encode(record); err != nil {
			return err
		}
	}
	return bw.Flush()
}

func waitForAnyJobResult(ctx context.Context, req input.Request) error {
	requests, err := applicationService.ResolveJobs(ctx, jobRequests(req.WaitAnyJobs))
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if writeErr := writeResult(req, result.Result{Status: result.StatusFailed, Summary: err.Error(), ChangedFiles: []string{}, Verification: []result.Verification{}, Metadata: result.Metadata{ExitCode: 2}}); writeErr != nil {
			return writeErr
		}
		return &usageError{}
	}
	ticker := time.NewTicker(jobWaitInterval)
	defer ticker.Stop()
	for {
		for _, request := range requests {
			res, err := applicationService.PollJobResult(ctx, request)
			if err != nil {
				return err
			}
			if res.Status != result.StatusRunning {
				return writeJobControlResult(ctx, req, res)
			}
		}
		<-ticker.C
	}
}

func showJobStatus(ctx context.Context, req input.Request) error {
	res, err := applicationService.JobStatus(ctx, app.JobRequest{
		CWD:   req.CWD,
		JobID: req.StatusJobID,
	})
	if err != nil {
		return err
	}
	return writeJobControlResult(ctx, req, res)
}

func showJobResult(ctx context.Context, req input.Request) error {
	res, err := applicationService.JobResult(ctx, app.JobRequest{
		CWD:   req.CWD,
		JobID: req.ResultJobID,
	})
	if err != nil {
		return err
	}
	return writeJobControlResult(ctx, req, res)
}

func waitForJobResult(ctx context.Context, req input.Request) error {
	res, err := waitForTerminalResult(ctx, req.CWD, req.WaitJobID)
	if err != nil {
		return err
	}
	return writeJobControlResult(ctx, req, res)
}

// waitForTerminalResult follows a job another process runs. A job whose record
// folder is gone reads as running only while its recorded worker is alive; it
// keeps its result when it finishes.
func waitForTerminalResult(ctx context.Context, cwd, id string) (result.Result, error) {
	ticker := time.NewTicker(jobWaitInterval)
	defer ticker.Stop()
	for {
		res, err := applicationService.PollJobResult(ctx, app.JobRequest{CWD: cwd, JobID: id})
		if err != nil || res.Status != result.StatusRunning {
			return res, err
		}
		<-ticker.C
	}
}

func cancelJob(ctx context.Context, req input.Request) error {
	res, err := applicationService.CancelJob(ctx, app.JobRequest{
		CWD:    req.CWD,
		JobID:  req.CancelJobID,
		Reason: strings.TrimSpace(req.TaskText),
	})
	if err != nil {
		return err
	}
	return writeJobControlResult(ctx, req, res)
}

func writeJobControlResult(ctx context.Context, req input.Request, res result.Result) error {
	if err := ensureCommandNotice(ctx); err != nil {
		return err
	}
	if err := writeResult(req, res); err != nil {
		return err
	}
	if res.Metadata.ExitCode == 4 {
		os.Exit(4)
	}
	// A job that ended with its worktree and kept no result has no final
	// message to hand over; --status only reports.
	if (req.WaitJobID != "" || len(req.WaitAnyJobs) > 0 || req.ResultJobID != "") && result.ResultNotKept(res) {
		return exitStatus(result.ExitResultNotKept)
	}
	// A waiter must not take a result as clean when the job never read
	// messages sent to it; --result and --status only report.
	if (req.WaitJobID != "" || len(req.WaitAnyJobs) > 0) && result.EndedUnread(res) {
		return exitStatus(result.ExitUnread)
	}
	return nil
}

func runAsyncJob(req input.Request) error {
	store := jobs.NewStore(req.CWD)
	workerLock, lockErr := store.AcquireWorkerLock(req.JobRunID)
	if lockErr == nil {
		defer workerLock.Close()
	}
	if req.JobRunAttempt != "" {
		// Register before running the agent: a child of a failed, abandoned
		// or superseded attempt exits here without running.
		var regErr error
		if lockErr == nil {
			regErr = store.RegisterWorkerWithLock(req.JobRunID, req.JobRunAttempt, jobs.SelfIdentity())
		} else {
			regErr = store.RegisterWorker(req.JobRunID, req.JobRunAttempt, jobs.SelfIdentity())
		}
		if regErr != nil {
			if errors.Is(regErr, jobs.ErrAttemptSuperseded) {
				fmt.Fprintf(os.Stderr, "peeragent: job %s no longer belongs to launch attempt %s; not running\n", req.JobRunID, req.JobRunAttempt)
				return nil
			}
			return regErr
		}
	} else if lockErr == nil {
		_ = store.MarkWorkerLock(req.JobRunID)
	}
	job, err := store.Load(req.JobRunID)
	if err != nil {
		return err
	}
	prompt, err := store.ReadPrompt(job.ID)
	if err != nil {
		return err
	}
	jobReq := requestFromJob(job, prompt)
	if jobReq.Worktree {
		res := result.Result{
			Status:       result.StatusFailed,
			Summary:      "worktree mode is recognized but not implemented yet",
			ChangedFiles: []string{},
			Verification: []result.Verification{},
			Metadata: result.Metadata{
				CWD:          jobReq.CWD,
				Agent:        agentID(jobReq),
				Access:       accessMode(jobReq),
				Profile:      jobReq.Profile,
				Effort:       jobReq.Effort,
				Model:        jobReq.Model,
				AgentSession: jobReq.Resume,
				ExitCode:     2,
				JobID:        job.ID,
			},
		}
		return finishAsyncJob(store, job, res)
	}

	ctx, stop := asyncJobContext()
	defer stop()
	ctx = executil.WithJobContext(ctx, job.ID, filepath.Dir(job.LogPath))
	ctx = executil.WithProgress(ctx, app.NewProgressRecorder(store, job.ID).Record)

	outputLimitRetried := false
	authRetried := false
	for attempt := 0; ; attempt++ {
		current, err := store.Load(job.ID)
		if err != nil {
			return err
		}
		if jobs.IsTerminalStatus(current.Status) {
			return nil
		}
		attemptReq := jobReq
		var carried app.TurnInbox
		// A resume carries its session's unread mail; so does a fresh
		// continuation of a turn whose folder was removed (its InboxSources).
		if jobReq.Resume != "" || len(current.InboxSources) > 0 {
			carried, err = app.PrepareTurnInbox(jobs.WithMailboxCommand(ctx, nil), current)
			if err != nil {
				return err
			}
			if carried.Text != "" {
				attemptReq.TaskText = strings.TrimSpace(attemptReq.TaskText) + carried.Text
			}
		}
		delegation := delegationFromRequest(attemptReq)
		delegation.ResumeOf = current.ResumeOf
		res, execResult, execErr := applicationService.DelegateWithExecution(ctx, delegation)
		if err := carried.Acknowledge(execResult, execErr); err != nil {
			// The turn ran: its result is written whatever its mail says.
			res.Metadata.RecordWarning = "settle the turn's messages: " + err.Error()
			fmt.Fprintln(os.Stderr, "peeragent: "+res.Metadata.RecordWarning)
		}
		res.Metadata.JobID = job.ID
		res.Metadata.CapacityRetries = attempt
		app.AdviseUnbegunTurn(current, &res)
		logPath := jobTargetLogPath(job)
		if attempt > 0 {
			logPath = filepath.Join(filepath.Dir(job.LogPath), fmt.Sprintf("target-retry-%d.log", attempt))
		}
		if !store.RecordRemoved(job.ID) {
			// A worktree removed during the turn took the job folder with it:
			// writing the log would make the folder again.
			attachExecutionLog(jobReq, &res, execResult, logPath)
		}
		if job.Spec.Image != nil && res.Status == result.StatusSuccess {
			finishImage(job, &res, execResult.Stdout)
		}
		outputLimit := res.Status == result.StatusOutputLimit
		authRequired := res.Status == result.StatusAuthRequired
		if (res.Status != result.StatusCapacity && !outputLimit && !authRequired) || (outputLimit && outputLimitRetried) || (authRequired && authRetried) || attempt >= job.Spec.RetryCapacity || res.Metadata.AgentSession == "" {
			return finishAsyncJob(store, job, res)
		}
		// Never start a fresh conversation on retry. Preserve all execution options,
		// continuing the same session with a continuation prompt instead of replaying work.
		jobReq.Resume = res.Metadata.AgentSession
		jobReq.TaskText = "Continue the task from where you stopped due to a capacity or connection failure."
		if outputLimit {
			outputLimitRetried = true
			jobReq.TaskText = "Continue from where you stopped at the output limit. Finish your handback concisely."
		}
		if authRequired {
			authRetried = true
			jobReq.TaskText = "Continue the task from where authentication stopped you, using the current login."
		}
		backoff := job.Spec.CapacityBackoff
		if backoff <= 0 {
			backoff = 10 * time.Minute
		}
		if outputLimit || authRequired {
			backoff = 0
		}
		proceed := false
		err = store.WithJobLockBlocking(job.ID, func() error {
			current, err := store.Load(job.ID)
			if err != nil {
				return err
			}
			if jobs.IsTerminalStatus(current.Status) {
				return nil
			}
			current.Spec.Resume = jobReq.Resume
			current.AgentSession = jobReq.Resume
			until := time.Now().UTC().Add(backoff)
			current.CapacityBackoffUntil = &until
			current.CapacityRetries = attempt
			current.FinalReceived = false
			if err := store.Save(current); err != nil {
				return err
			}
			proceed = true
			return nil
		})
		if errors.Is(err, fs.ErrNotExist) && store.RecordRemoved(job.ID) {
			// The worktree went with the job's record: no retry, keep this result.
			return finishAsyncJob(store, job, res)
		}
		if err != nil {
			return err
		}
		if !proceed {
			return nil
		}
		select {
		case <-time.After(backoff):
		case <-ctx.Done():
			return nil
		}
		if err := store.WithJobLockBlocking(job.ID, func() error {
			current, err := store.Load(job.ID)
			if err != nil {
				return err
			}
			if jobs.IsTerminalStatus(current.Status) {
				return nil
			}
			current.CapacityBackoffUntil = nil
			current.CapacityRetries = attempt + 1
			return store.Save(current)
		}); err != nil {
			if errors.Is(err, fs.ErrNotExist) && store.RecordRemoved(job.ID) {
				return finishAsyncJob(store, job, res)
			}
			return err
		}
	}
}

func requestFromJob(job jobs.Job, prompt string) input.Request {
	fullAccess, worktree := accessFlagsFromSpec(job.Spec)
	req := input.Request{
		NoPreamble:      job.Spec.NoPreamble,
		KeepTerminalEnv: job.Spec.KeepTerminalEnv,
		TaskText:        prompt,
		CWD:             job.CWD,
		JSON:            job.Spec.JSON,
		Agent:           job.Spec.Agent,
		Profile:         job.Spec.Profile,
		Account:         job.Spec.Account,
		ResumeAccount:   job.Spec.ResumeAccount,
		Effort:          job.Spec.Effort,
		Model:           job.Spec.Model,
		Resume:          job.Spec.Resume,
		FullAccess:      fullAccess,
		Worktree:        worktree,
	}
	return req
}

func accessFlagsFromSpec(spec jobs.ExecSpec) (fullAccess bool, worktree bool) {
	switch spec.Access {
	case "worktree":
		return false, true
	case "full-access":
		return true, false
	default:
		return spec.FullAccess, spec.Worktree
	}
}

func finishAsyncJob(store jobs.Store, job jobs.Job, res result.Result) error {
	return app.FinishJob(store, job, res)
}

func accessMode(req input.Request) string {
	switch {
	case req.Worktree:
		return "worktree"
	case req.FullAccess:
		return "full-access"
	default:
		return "default"
	}
}

func writeResult(req input.Request, res result.Result) error {
	if req.JSON {
		encoded, err := result.FormatJSON(res)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(os.Stdout, string(encoded))
		return err
	}
	text := result.FormatText(res)
	_, err := fmt.Fprintln(os.Stdout, text)
	return err
}

func details(stdout string, stderr string) string {
	switch {
	case stdout != "" && stderr != "":
		return "stdout:\n" + stdout + "\n\nstderr:\n" + stderr
	case stdout != "":
		return "stdout:\n" + stdout
	case stderr != "":
		return "stderr:\n" + stderr
	default:
		return ""
	}
}

func attachExecutionLog(req input.Request, res *result.Result, execResult executil.Result, logPath string) {
	path, err := writeExecutionLog(req, execResult, logPath)
	if err == nil && path != "" {
		res.Metadata.LogPath = path
	}
}

func writeExecutionLog(req input.Request, execResult executil.Result, logPath string) (string, error) {
	stdout, stderr := rawOutput(execResult)
	content := details(stdout, stderr)
	if content == "" {
		return "", nil
	}
	if logPath == "" {
		logPath = runLogPath(req.CWD, agentID(req))
	}
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		return "", err
	}
	// The raw stream holds tool payloads (files read, commands run): it is
	// private, as the job's prompt is not.
	if err := jobs.AtomicWriteFile(logPath, []byte(content+"\n"), 0o600); err != nil {
		return "", err
	}
	return logPath, nil
}

func rawOutput(execResult executil.Result) (string, string) {
	stdout := execResult.RawStdout
	if stdout == "" {
		stdout = execResult.Stdout
	}
	stderr := execResult.RawStderr
	if stderr == "" {
		stderr = execResult.Stderr
	}
	return stdout, stderr
}

func runLogPath(cwd string, agent string) string {
	name := fmt.Sprintf("%s-%d-%s.log", time.Now().UTC().Format("20060102T150405.000000000Z"), os.Getpid(), agent)
	return filepath.Join(cwd, ".peeragent", "runs", name)
}

func jobTargetLogPath(job jobs.Job) string {
	return filepath.Join(filepath.Dir(job.LogPath), "target.log")
}

func resultFromExecution(req input.Request, execResult executil.Result, execErr error) result.Result {
	return app.ResultFromExecution(delegationFromRequest(req), execResult, execErr)
}

func delegationFromRequest(req input.Request) input.Delegation {
	return input.Delegation{
		Image:                  req.Image,
		NoPreamble:             req.NoPreamble,
		KeepTerminalEnv:        req.KeepTerminalEnv,
		AllowConcurrentSession: req.AllowConcurrentSession,
		IfIdle:                 req.IfIdle,
		RetryCapacity:          req.RetryCapacity,
		CapacityBackoff:        req.CapacityBackoff,
		TaskText:               req.TaskText,
		NewAssignment:          req.NewAssignment,
		CWD:                    req.CWD,
		Agent:                  agentID(req),
		FullAccess:             req.FullAccess,
		Profile:                req.Profile,
		Account:                req.Account,
		ResumeAccount:          req.ResumeAccount,
		Effort:                 req.Effort,
		Model:                  req.Model,
		InheritEffort:          req.InheritEffort,
		InheritModel:           req.InheritModel,
		Resume:                 req.Resume,
		Key:                    req.Key,
		Returns:                req.Returns,
	}
}

func agentID(req input.Request) string {
	if req.Agent == "" {
		return "codex"
	}
	return req.Agent
}
