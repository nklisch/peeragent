// Package app contains peeragent's inbound-adapter-independent application
// services. It returns typed results and errors; formatting and process exit
// decisions remain in cmd/peeragent.
package app

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"

	"github.com/nklisch/peeragent/internal/agent"
	"github.com/nklisch/peeragent/internal/executil"
	"github.com/nklisch/peeragent/internal/heavy"
	"github.com/nklisch/peeragent/internal/input"
	"github.com/nklisch/peeragent/internal/jobs"
	"github.com/nklisch/peeragent/internal/result"
)

type Options struct {
	Executor          TargetExecutor
	Launcher          JobLauncher
	BlockingLauncher  BlockingJobLauncher
	Follower          FollowerManager
	Executable        func() (string, error)
	WorkingDirectory  func() (string, error)
	ProcessController ProcessController
}

type Service struct {
	executor          TargetExecutor
	launcher          JobLauncher
	blockingLauncher  BlockingJobLauncher
	follower          FollowerManager
	executable        func() (string, error)
	workingDirectory  func() (string, error)
	processController ProcessController
}

type TargetExecutor interface {
	Execute(context.Context, input.Delegation) (executil.Result, error)
}

// JobWorker retains the native child handle until Wait collects its exit.
type JobWorker interface {
	Wait() (int, error)
}

type BlockingJobLauncher interface {
	Start(executable string, job jobs.Job) (JobWorker, error)
}

type JobLauncher interface {
	Launch(executable string, job jobs.Job) error
}

func NewService(opts Options) *Service {
	if opts.Executor == nil {
		opts.Executor = targetExecutor{}
	}
	follower := opts.Follower
	if follower == nil {
		if opts.Launcher == nil {
			follower = defaultFollowerManager()
		} else {
			follower = noopFollowerManager{}
		}
	}
	if opts.Launcher == nil {
		opts.Launcher = ProcessLauncher{}
	}
	if opts.BlockingLauncher == nil {
		opts.BlockingLauncher = ProcessLauncher{}
	}
	if opts.Executable == nil {
		opts.Executable = os.Executable
	}
	if opts.WorkingDirectory == nil {
		opts.WorkingDirectory = os.Getwd
	}
	if opts.ProcessController == nil {
		opts.ProcessController = processController{}
	}
	return &Service{
		executor:          opts.Executor,
		launcher:          opts.Launcher,
		blockingLauncher:  opts.BlockingLauncher,
		follower:          follower,
		executable:        opts.Executable,
		workingDirectory:  opts.WorkingDirectory,
		processController: opts.ProcessController,
	}
}

// Delegate executes one normalized delegation. A non-zero target exit is a
// valid failed result. An executor error is also represented in the result for
// CLI parity, then returned so protocol adapters can report infrastructure
// failures as tool errors rather than successful structured output.
func (s *Service) Delegate(ctx context.Context, delegation input.Delegation) (result.Result, error) {
	res, _, err := s.DelegateWithExecution(ctx, delegation)
	return res, err
}

// Keep one claimed job while another process holds a lock or the OS
// temporarily cannot start a process. Four five-second lock attempts plus
// backoff fit within the follower's 30-second wait for a starting worker.
func retryResumeStart(ctx context.Context, start func() (started bool, err error)) error {
	for delay := time.Second; ; delay *= 2 {
		if err := ctx.Err(); err != nil {
			return err
		}
		started, err := start()
		if started || (!errors.Is(err, jobs.ErrLockBusy) && !errors.Is(err, syscall.EAGAIN)) {
			return err
		}
		if delay > 4*time.Second {
			return fmt.Errorf("resume startup failed after 4 attempts: %w", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
	}
}

// DelegateWithExecution is the CLI-facing form of Delegate. The raw execution
// value lets the CLI preserve its existing diagnostic log behavior without
// making raw target output part of the application result contract.
func (s *Service) DelegateWithExecution(ctx context.Context, delegation input.Delegation) (result.Result, executil.Result, error) {
	if s == nil || s.executor == nil {
		return refusedLaunch(delegation, errors.New("delegation service has no executor")), executil.Result{ExitCode: 1}, errors.New("delegation service has no executor")
	}
	if ctx == nil {
		err := errors.New("delegation context is nil")
		return refusedLaunch(delegation, err), executil.Result{ExitCode: 1}, err
	}
	if err := ctx.Err(); err != nil {
		return refusedLaunch(delegation, err), executil.Result{ExitCode: 1}, err
	}

	var execResult executil.Result
	var execErr error
	if delegation.ResumeOf == nil {
		execResult, execErr = s.executor.Execute(ctx, delegation)
	} else {
		execErr = retryResumeStart(ctx, func() (bool, error) {
			var err error
			execResult, err = s.executor.Execute(ctx, delegation)
			// A later account handoff can also hit a busy lock. Never replay an
			// attempt that already reached the agent.
			started := execResult.TurnStarted || len(execResult.Attempts) > 0 || execResult.FinalMessage != ""
			return started, err
		})
	}
	res := ResultFromExecution(delegation, execResult, execErr)
	if res.Metadata.AgentSession != "" {
		if err := jobs.IndexSession(delegation.Agent, res.Metadata.AgentSession, delegation.CWD); err != nil {
			res.Metadata.IndexWarning = err.Error()
		}
	}
	return res, execResult, execErr
}

// Launch creates and starts a tracked async job. Job metadata is persisted
// before starting the child, preserving the existing cancellation and terminal
// race behavior while moving process startup behind an injectable port.
func (s *Service) Launch(ctx context.Context, delegation input.Delegation) (result.Result, error) {
	var start func(string, jobs.Job) error
	if s != nil && s.launcher != nil {
		start = s.launcher.Launch
		if delegation.ResumeOf != nil {
			start = func(executable string, job jobs.Job) error {
				return retryResumeStart(ctx, func() (bool, error) { return false, s.launcher.Launch(executable, job) })
			}
		}
	}
	return s.launchJob(ctx, delegation, start, delegation.ResumeOf == nil)
}

// LaunchBlocking keeps the worker handle instead of releasing it. The caller
// must Wait exactly once, on every successful launch, including failure results.
func (s *Service) LaunchBlocking(ctx context.Context, delegation input.Delegation) (result.Result, JobWorker, error) {
	var worker JobWorker
	var start func(string, jobs.Job) error
	if s != nil && s.blockingLauncher != nil {
		start = func(executable string, job jobs.Job) error {
			var err error
			worker, err = s.blockingLauncher.Start(executable, job)
			return err
		}
	}
	res, err := s.launchJob(ctx, delegation, start, false)
	return res, worker, err
}

func (s *Service) launchJob(ctx context.Context, delegation input.Delegation, start func(string, jobs.Job) error, withFollower bool) (result.Result, error) {
	if s == nil || start == nil {
		err := errors.New("delegation service has no job launcher")
		return refusedLaunch(delegation, err), err
	}
	if ctx == nil {
		err := errors.New("delegation context is nil")
		return refusedLaunch(delegation, err), err
	}
	if err := ctx.Err(); err != nil {
		return refusedLaunch(delegation, err), err
	}
	launch := func() (result.Result, error) {
		return protectSession(delegation, func(delegation input.Delegation, previous []jobs.Job) (result.Result, error) {
			return s.launch(delegation, start, previous, withFollower)
		})
	}
	if delegation.Key == "" {
		return launch()
	}
	// A caller key names one intended turn: a relaunch under it returns the
	// job it started, so a retried request never starts a second turn.
	var res result.Result
	var launchErr error
	keyed, reused, err := jobs.WithLaunchKey(delegation.Key, func(prior jobs.KeyedLaunch) (bool, error) {
		_, err := jobs.NewStore(prior.CWD).Load(prior.ID)
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return err == nil, err
	}, func() (jobs.KeyedLaunch, error) {
		res, launchErr = launch()
		if launchErr != nil {
			return jobs.KeyedLaunch{}, launchErr
		}
		return jobs.KeyedLaunch{ID: res.Metadata.JobID, CWD: delegation.CWD}, nil
	})
	if launchErr != nil {
		return res, launchErr
	}
	if err != nil {
		return refusedLaunch(delegation, err), err
	}
	if reused {
		prior, err := s.JobStatus(ctx, JobRequest{CWD: keyed.CWD, JobID: keyed.ID})
		if err != nil {
			return refusedLaunch(delegation, err), err
		}
		prior.KeyReused = true
		prior.Metadata.WaitCommand = waitCommand(keyed.ID)
		return prior, nil
	}
	return res, nil
}

// waitCommand is the one command that follows a job to its hand-off.
func waitCommand(id string) string { return "peeragent wait " + id }

func (s *Service) launch(delegation input.Delegation, start func(string, jobs.Job) error, previous []jobs.Job, withFollower bool) (result.Result, error) {
	for _, prior := range previous {
		if prior.IndexedOnly && sameJobDirectory(prior.CWD, delegation.CWD) {
			if _, err := os.Stat(delegation.CWD); os.IsNotExist(err) {
				// A resumed conversation needs the replacement worktree, not a
				// silently recreated empty directory where the old source lived.
				err := fmt.Errorf("previous job directory %q was removed; use --cwd <existing replacement worktree> to resume without recreating an empty directory", delegation.CWD)
				return refusedLaunch(delegation, err), err
			}
		}
	}
	delegation, warning, err := resumeOptions(delegation, previous)
	if err == nil {
		err = checkAccount(delegation.Agent, delegation.Account)
	}
	if err != nil {
		res := refusedLaunch(delegation, err)
		res.Metadata.ExitCode = 2
		return res, err
	}
	if delegation.Resume != "" && delegation.ResumeAccount == "" && (delegation.Agent == string(agent.GeminiID) || delegation.Agent == string(agent.CodexID)) {
		delegation.ResumeAccount = sessionAccount(previous)
	}
	delegation.TaskText = movedFolderNote(delegation, previous) + delegation.TaskText
	store := jobs.NewStore(delegation.CWD)
	job, err := store.CreateWithID(delegation.JobID, delegation.CWD, execSpecFromDelegation(delegation), delegation.TaskText)
	if err != nil {
		wrapped := fmt.Errorf("create async job: %w", err)
		return refusedLaunch(delegation, wrapped), wrapped
	}
	job.ResumeWarning = warning
	// The session and its account are one pair from the start: a resume
	// refused before agy opens the session keeps pointing at its account.
	job.SessionAccount = delegation.ResumeAccount
	job.Origin = delegation.Origin
	if job.Origin == nil && !delegation.NewAssignment {
		if latest, ok := latestSessionJob(previous); ok {
			job.Origin = assignmentOf(latest)
		}
	}
	job.Key, job.ResumeOf, job.FollowerUnit = delegation.Key, delegation.ResumeOf, delegation.FollowerUnit

	for _, prior := range previous {
		if prior.IndexedOnly {
			continue
		}
		job.InboxSources = append(job.InboxSources, jobs.InboxSource{JobID: prior.ID, CWD: prior.CWD})
	}
	job.InboxSources = append(job.InboxSources, delegation.InboxFrom...)
	if branch, err := exec.Command("git", "-C", job.CWD, "rev-parse", "--abbrev-ref", "HEAD").Output(); err == nil {
		job.Branch = strings.TrimSpace(string(branch))
	}
	if head, err := exec.Command("git", "-C", job.CWD, "rev-parse", "HEAD").Output(); err == nil {
		job.StartRevision = strings.TrimSpace(string(head))
	}
	// Its id was known before this: whoever holds it may have canceled the job while Git was asked.
	ended := false
	if err := store.WithJobLockBlocking(job.ID, func() error {
		current, err := store.Load(job.ID)
		if err != nil {
			return err
		}
		if ended = jobs.IsTerminalStatus(current.Status); ended {
			return nil
		}
		return store.Save(job)
	}); err != nil {
		return failedJobResult(delegation, job, err), err
	}
	if ended {
		return s.JobResult(context.Background(), JobRequest{CWD: job.CWD, JobID: job.ID})
	}
	if err := recordLauncher(job); err != nil {
		return failedJobResult(delegation, job, err), err
	}
	_, indexErr := jobs.WriteIndexedJob(jobs.JobIndexEntry(job))
	if indexErr == nil && job.Session() != "" {
		indexErr = jobs.IndexSessionJob(job.Session(), job.ID, job.CWD)
	}
	if indexErr == nil {
		indexErr = jobs.PruneJobIndex()
	}
	executable, err := s.executable()
	if err != nil {
		wrapped := fmt.Errorf("resolve peeragent executable: %w", err)
		return failedJobResult(delegation, job, wrapped), errors.Join(wrapped, settleFailedStart(store, job, wrapped))
	}
	if err := start(executable, job); err != nil {
		wrapped := fmt.Errorf("launch async job: %w", err)
		return failedJobResult(delegation, job, wrapped), errors.Join(wrapped, settleFailedStart(store, job, wrapped))
	}

	var followerWarn string
	if withFollower && delegation.Returns != "" && s.follower != nil &&
		(job.FollowerUnit == "" || !s.follower.Active(context.Background(), job.FollowerUnit)) {
		unit, followErr := s.follower.Start(executable, job)
		if followErr != nil {
			followerWarn = followErr.Error() + "; follow it with " + waitCommand(job.ID)
		} else if unit == "" {
			followerWarn = "automatic follower disabled or unavailable; follow it with " + waitCommand(job.ID)
		} else {
			job.FollowerUnit = unit
			if err := store.WithJobLockBlocking(job.ID, func() error {
				current, err := store.Load(job.ID)
				if err != nil {
					return err
				}
				current.FollowerUnit = unit
				return store.Save(current)
			}); err != nil && !errors.Is(err, fs.ErrNotExist) {
				followerWarn = "record follower unit: " + err.Error()
			}
		}
	}

	res := runningJobResult(delegation, job)
	if indexErr != nil {
		res.Metadata.IndexWarning = indexErr.Error()
	}
	if followerWarn != "" {
		res.Metadata.RecordWarning = followerWarn
	}
	return res, nil
}

func execSpecFromDelegation(delegation input.Delegation) jobs.ExecSpec {
	return jobs.ExecSpec{
		Image:            delegation.Image,
		NoPreamble:       delegation.NoPreamble,
		KeepTerminalEnv:  delegation.KeepTerminalEnv,
		RetryCapacity:    delegation.RetryCapacity,
		CapacityBackoff:  delegation.CapacityBackoff,
		Agent:            delegation.Agent,
		Access:           accessMode(delegation),
		Profile:          delegation.Profile,
		Effort:           delegation.Effort,
		Model:            delegation.Model,
		Resume:           delegation.Resume,
		Account:          delegation.Account,
		ResumeAccount:    delegation.ResumeAccount,
		JSON:             true,
		FullAccess:       delegation.FullAccess,
		SandboxRequested: !delegation.FullAccess,
		Returns:          delegation.Returns,
	}
}

func runningJobResult(delegation input.Delegation, job jobs.Job) result.Result {
	return result.Result{
		Status:       result.StatusRunning,
		Summary:      fmt.Sprintf("%s implementation job started", agentDisplayName(delegation)),
		ChangedFiles: []string{},
		Verification: []result.Verification{},
		Metadata: result.Metadata{
			ResumeWarning:    job.ResumeWarning,
			MessagingEnabled: job.MessagingEnabled,
			MessagingSource:  "recorded in job.json",
			KeepTerminalEnv:  delegation.KeepTerminalEnv,
			CWD:              delegation.CWD,
			Agent:            delegation.Agent,
			Access:           accessMode(delegation),
			Profile:          delegation.Profile,
			Effort:           delegation.Effort,
			Model:            delegation.Model,
			ExitCode:         0,
			JobID:            job.ID,
			WaitCommand:      waitCommand(job.ID),
			FollowerUnit:     job.FollowerUnit,
		},
	}
}

// refusedLaunch answers a launch that started nothing.
func refusedLaunch(delegation input.Delegation, err error) result.Result {
	return result.Result{
		Status:       result.StatusRefused,
		Summary:      jobs.ShortenIDs(err.Error()),
		ChangedFiles: []string{},
		Verification: []result.Verification{},
		Metadata: result.Metadata{
			KeepTerminalEnv: delegation.KeepTerminalEnv,
			CWD:             delegation.CWD,
			Agent:           delegation.Agent,
			Access:          accessMode(delegation),
			Profile:         delegation.Profile,
			Effort:          delegation.Effort,
			Model:           delegation.Model,
			ExitCode:        1,
		},
	}
}

func failedJobResult(delegation input.Delegation, job jobs.Job, err error) result.Result {
	res := refusedLaunch(delegation, err)
	res.Status, res.Summary = result.StatusFailed, err.Error() // It has its job.
	res.Metadata.ResumeWarning = job.ResumeWarning
	res.Metadata.JobID = job.ID
	if errors.Is(err, executil.ErrScopeUnavailable) {
		res.Failure = executil.FailureScopeUnavailable
		res.Metadata.StopReason = executil.FailureScopeUnavailable
		res.Metadata.StopMessage = err.Error()
	}
	return res
}

func accessMode(delegation input.Delegation) string {
	if delegation.FullAccess {
		return "full-access"
	}
	return "default"
}

func agentDisplayName(delegation input.Delegation) string {
	return agentDefinition(delegation.Agent).DisplayName
}

// ProcessLauncher is the production worker process adapter. It intentionally
// owns only process setup; job state remains owned by the application service
// and jobs.Store so other inbound adapters can use the same state contract.
//
// The dependencies are nil for normal production construction and default to
// the operating-system operations below. Keeping them as function dependencies
// makes post-start cleanup failures deterministic to test without using file
// permissions or replacing process-global functions.
type ProcessLauncher struct {
	command        func(string, ...string) *exec.Cmd
	writePID       func(jobs.Store, string, int) error
	releaseProcess func(*os.Process) error
	moveWorker     func(pid int, jobID string) (bool, error)
	inPeerSlice    func() bool
}

// Launch detaches the handle for async callers; Start retains it for blocking
// callers. Both paths persist the PID inside the session check/start lock.
func (l ProcessLauncher) Launch(executable string, job jobs.Job) error {
	if job.ResumeOf != nil {
		return launchResumeWorker(executable, job)
	}
	return l.launchDetached(executable, job)
}

func (l ProcessLauncher) launchDetached(executable string, job jobs.Job) error {
	worker, err := l.start(executable, job)
	if err != nil {
		return err
	}
	release := l.releaseProcess
	if release == nil {
		release = func(process *os.Process) error { return process.Release() }
	}
	if err := release(worker.cmd.Process); err != nil {
		_ = jobs.NewStore(job.CWD).RemovePID(job.ID)
		cleanupStartedProcess(worker.cmd)
		return err
	}
	return nil
}

func (l ProcessLauncher) Start(executable string, job jobs.Job) (JobWorker, error) {
	worker, err := l.start(executable, job)
	if err != nil {
		return nil, err
	}
	return worker, nil
}

type processWorker struct{ cmd *exec.Cmd }

func (w *processWorker) Wait() (int, error) {
	err := w.cmd.Wait()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return exit.ExitCode(), nil
	}
	if err != nil {
		return 1, err
	}
	return w.cmd.ProcessState.ExitCode(), nil
}

func (l ProcessLauncher) start(executable string, job jobs.Job) (*processWorker, error) {
	command := l.command
	if command == nil {
		command = exec.Command
	}
	writePID := l.writePID
	if writePID == nil {
		// The parent's PID publication is the same conditional registration
		// the child makes for itself: only this attempt's worker is accepted.
		writePID = func(store jobs.Store, id string, pid int) error {
			return store.RegisterWorker(id, job.Attempt, jobs.IdentifyProcess(pid))
		}
	}
	args := []string{"--job-run", job.ID, "--cwd", job.CWD}
	if job.Attempt != "" {
		args = append(args, "--job-attempt", job.Attempt)
	}
	cmd := command(executable, args...)
	cmd.Dir = job.CWD
	cmd.Env = heavy.LaunchEnvironment(cmd.Environ())
	logFile, err := os.OpenFile(job.LogPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil, err
	}
	defer logFile.Close()
	cmd.Stdout, cmd.Stderr = logFile, logFile
	jobs.ApplyDetachAttrs(cmd)
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	moveWorker := l.moveWorker
	if moveWorker == nil {
		moveWorker = executil.MovePIDToWorkerScope
	}
	inPeerSlice := l.inPeerSlice
	if inPeerSlice == nil {
		inPeerSlice = executil.InPeerSlice
	}
	var workerScopeNote string
	if _, moveErr := moveWorker(cmd.Process.Pid, job.ID); moveErr != nil {
		mode, _ := executil.ParseScopeMode(os.Getenv(executil.ScopeEnvVar))
		if inPeerSlice() && mode == executil.ScopeRequired {
			cleanupStartedProcess(cmd)
			return nil, fmt.Errorf("%w: move worker for job %s into %s: %v", executil.ErrScopeUnavailable, job.ID, executil.WorkerSlice, moveErr)
		}
		workerScopeNote = "unmoved: " + moveErr.Error()
	}
	store := jobs.NewStore(job.CWD)
	if workerScopeNote != "" {
		_ = store.WithJobLock(job.ID, func() error {
			current, err := store.Load(job.ID)
			if err != nil || jobs.IsTerminalStatus(current.Status) {
				return err
			}
			current.WorkerScopeNote = workerScopeNote
			return store.Save(current)
		})
	}
	if err := writePID(store, job.ID, cmd.Process.Pid); err != nil {
		cleanupStartedProcess(cmd)
		return nil, err
	}
	return &processWorker{cmd: cmd}, nil
}

func cleanupStartedProcess(cmd *exec.Cmd) {
	_ = jobs.SignalProcessGroup(cmd.Process.Pid, jobs.KillSignal())
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
}

// settleFailedStart seals a created job whose start failed with that cause,
// through the terminal path, unless a real result or an attached worker
// already won. A claimed resume stays with its follower, which records the
// failed claim. An error leaves the start discoverable: it settles once this
// launcher is gone (WorkerGone, StartAbandoned).
func settleFailedStart(store jobs.Store, job jobs.Job, cause error) error {
	if job.ResumeOf != nil {
		return nil
	}
	current, err := store.Load(job.ID)
	if err != nil {
		return err
	}
	if jobs.IsTerminalStatus(current.Status) || store.StartOf(current) == jobs.StartRegistered {
		return nil
	}
	stopReason := "launch_failed"
	failure := ""
	if errors.Is(cause, executil.ErrScopeUnavailable) {
		stopReason = executil.FailureScopeUnavailable
		failure = executil.FailureScopeUnavailable
	}
	res := result.Result{Status: result.StatusFailed, Failure: failure, Summary: "the job's worker could not start: " + cause.Error(),
		FailureReason: cause.Error(), ChangedFiles: []string{}, Verification: []result.Verification{},
		Metadata: result.Metadata{JobID: current.ID, CWD: current.CWD, ExitCode: 1, StopReason: stopReason, StopMessage: cause.Error()}}
	return FinishJob(store, current, res)
}
