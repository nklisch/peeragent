package executil

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"time"
)

// outputDrainGrace bounds how long a target's output may stay open after the
// target exits, held by a descendant, before the conversation counts it gone
// and Finish closes the output itself.
const outputDrainGrace = 2 * time.Second

// InteractiveOptions starts a target that talks over its standard streams for
// the whole run, such as an ACP server.
type InteractiveOptions struct {
	Name            string
	Args            []string
	CWD             string
	KeepTerminalEnv bool
	// Env is added after the job environment; a later entry replaces an
	// earlier one with the same name.
	Env []string
	// EnvRemoved names variables dropped from the inherited environment.
	EnvRemoved []string
}

// Interactive is a started target. One goroutine writes its stdin from a
// queue and one reads its stdout, so neither the caller nor the reader ever
// blocks on the target: a target that stops reading cannot hold a request, a
// reply or a cancellation, and Finish can always close its stdin. The process
// runs in its own group (a Job Object on Windows), owned as observed runs are:
// it is stopped as a group, and reaped only by Finish, after its group is
// stopped, so nothing it started outlives it.
type Interactive struct {
	cmd    *exec.Cmd
	owned  *ownedCommand
	stdin  io.WriteCloser
	stdout io.ReadCloser
	stderr lockedBuffer
	// output is written only by the reader, and read after outputDone.
	output bytes.Buffer

	inputMu   sync.Mutex
	inputWake *sync.Cond
	queue     [][]byte
	inputEnd  bool
	inputErr  error
	inputDone chan struct{}
	stdinOnce sync.Once

	readOnce   sync.Once
	outputDone chan struct{}
	exited     chan struct{}
	exitErr    error
	gone       chan struct{}

	finishOnce   sync.Once
	exitCode     int
	finishErr    error
	scopeAttempt *attemptScope
	scopeOutcome attemptResult
}

// StartInteractive starts the target with the job environment and the
// terminal-control variables removed, as OSRunner does. Nothing is read from
// its stdout until Read.
func StartInteractive(ctx context.Context, opts InteractiveOptions) (*Interactive, error) {
	// Cancellation is the adapter's: it may need to tell the target first.
	cmd, err := commandContext(context.Background(), opts.Name, opts.Args)
	if err != nil {
		return nil, fmt.Errorf("run %s: %w", opts.Name, err)
	}
	attempt, err := beginAttemptScope(ctx, cmd)
	if err != nil {
		return nil, fmt.Errorf("prepare %s scope: %w", opts.Name, err)
	}
	cmd.Dir = opts.CWD
	baseEnv := prependPathEnvironment(ctx, jobEnvironment(ctx, targetEnvironment(cmd.Environ(), opts.KeepTerminalEnv)))
	cmd.Env = append(withoutVariables(baseEnv, opts.EnvRemoved), opts.Env...)
	prepareOwnedCommand(cmd)
	// A descendant holding stderr cannot hold the reap past this.
	cmd.WaitDelay = outputDrainGrace
	p := &Interactive{cmd: cmd, scopeAttempt: attempt, inputDone: make(chan struct{}), outputDone: make(chan struct{}), exited: make(chan struct{}), gone: make(chan struct{})}
	p.inputWake = sync.NewCond(&p.inputMu)
	cmd.Stderr = &p.stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		if attempt != nil {
			_ = attempt.end()
		}
		return nil, fmt.Errorf("run %s: %w", opts.Name, err)
	}
	if attempt != nil {
		attempt.startWatch()
	}
	owned, err := ownProcessTree(cmd)
	if err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		if attempt != nil {
			_ = attempt.end()
		}
		return nil, fmt.Errorf("own target process: %w", err)
	}
	p.stdin, p.stdout, p.owned = stdin, stdout, owned
	go func() {
		// An exit that could not be observed counts as exited; Finish then
		// stops the group before it reaps, so the reap cannot wait forever.
		p.exitErr = owned.waitExit()
		close(p.exited)
	}()
	go p.write()
	go p.watchGone()
	return p, nil
}

// withoutVariables drops the named variables (any case on Windows) from env.
func withoutVariables(env, names []string) []string {
	if len(names) == 0 {
		return env
	}
	kept := env[:0:0]
	for _, entry := range env {
		name, _, _ := strings.Cut(entry, "=")
		drop := false
		for _, removed := range names {
			if name == removed || runtime.GOOS == "windows" && strings.EqualFold(name, removed) {
				drop = true
			}
		}
		if !drop {
			kept = append(kept, entry)
		}
	}
	return kept
}

// CommandContext is how every target is started: on Windows an npm .cmd or
// .bat shim is run through cmd.exe with its arguments kept intact.
func CommandContext(ctx context.Context, name string, args []string) (*exec.Cmd, error) {
	return commandContext(ctx, name, args)
}

// Read starts reading stdout. onLine receives each complete line, without its
// newline, on the one reading goroutine, in order. Only the first call counts.
func (p *Interactive) Read(onLine func([]byte)) {
	p.readOnce.Do(func() { go p.read(onLine) })
}

func (p *Interactive) read(onLine func([]byte)) {
	defer close(p.outputDone)
	reader := bufio.NewReaderSize(p.stdout, 64*1024)
	for {
		line, err := reader.ReadBytes('\n')
		p.output.Write(line)
		line = bytes.TrimRight(line, "\r\n")
		if len(line) > 0 && onLine != nil {
			onLine(line)
		}
		if err != nil {
			return
		}
	}
}

// watchGone closes gone once the conversation can say nothing more: its
// output ended, or the target exited and a descendant kept its output open
// past outputDrainGrace.
func (p *Interactive) watchGone() {
	defer close(p.gone)
	select {
	case <-p.outputDone:
		return
	case <-p.exited:
	}
	timer := time.NewTimer(outputDrainGrace)
	defer timer.Stop()
	select {
	case <-p.outputDone:
	case <-timer.C:
	}
}

// Send queues one line for the target's stdin and returns at once; lines are
// written in order. It fails once input has ended or a write failed.
func (p *Interactive) Send(line []byte) error {
	data := make([]byte, len(line)+1)
	copy(data, line)
	data[len(line)] = '\n'
	p.inputMu.Lock()
	defer p.inputMu.Unlock()
	if p.inputErr != nil {
		return p.inputErr
	}
	if p.inputEnd {
		return errInputClosed
	}
	p.queue = append(p.queue, data)
	p.inputWake.Signal()
	return nil
}

var errInputClosed = errors.New("target input is closed")

func (p *Interactive) write() {
	defer close(p.inputDone)
	defer p.closeStdin()
	for {
		p.inputMu.Lock()
		for len(p.queue) == 0 && !p.inputEnd {
			p.inputWake.Wait()
		}
		if len(p.queue) == 0 {
			p.inputMu.Unlock()
			return
		}
		data := p.queue[0]
		p.queue = p.queue[1:]
		p.inputMu.Unlock()
		if _, err := p.stdin.Write(data); err != nil {
			p.inputMu.Lock()
			p.inputErr, p.inputEnd, p.queue = fmt.Errorf("write to target: %w", err), true, nil
			p.inputMu.Unlock()
			return
		}
	}
}

// closeInput ends input once the queued lines are written.
func (p *Interactive) closeInput() {
	p.inputMu.Lock()
	p.inputEnd = true
	p.inputWake.Signal()
	p.inputMu.Unlock()
}

// abortInput drops queued lines and closes stdin at once; on Unix closing it
// also ends a write the target is not reading.
func (p *Interactive) abortInput() {
	p.inputMu.Lock()
	p.inputEnd, p.queue = true, nil
	p.inputWake.Signal()
	p.inputMu.Unlock()
	p.closeStdin()
}

func (p *Interactive) closeStdin() { p.stdinOnce.Do(func() { _ = p.stdin.Close() }) }

// Pid is the target's process id; its group has the same number until
// Finish reaps it.
func (p *Interactive) Pid() int { return p.cmd.Process.Pid }

// Gone is closed once the target can say nothing more: its output ended, or
// it exited and a descendant held its output open past outputDrainGrace.
func (p *Interactive) Gone() <-chan struct{} { return p.gone }

// Exited is closed once the target process has exited; it is not yet reaped.
func (p *Interactive) Exited() <-chan struct{} { return p.exited }

// Stop ends the target's whole owned group and its input. It is a no-op once
// Finish reaps.
func (p *Interactive) Stop() error {
	p.abortInput()
	return p.owned.stop()
}

// Finish ends the target and reaps it, and returns its exit code; later calls
// return the first result. It closes stdin once queued lines are written,
// which ends a well-behaved target, and waits up to grace for the target to
// exit; past grace, or as soon as ctx ends, it stops the group. Once the
// target has exited it stops the group again, so no descendant outlives it,
// gives output a descendant still holds outputDrainGrace, then closes it.
func (p *Interactive) Finish(ctx context.Context, grace time.Duration) (int, error) {
	p.finishOnce.Do(func() { p.exitCode, p.finishErr = p.finish(ctx, grace) })
	return p.exitCode, p.finishErr
}

func (p *Interactive) finish(ctx context.Context, grace time.Duration) (int, error) {
	// Read before the reap: Wait closes the pipe, and an unread pipe could
	// hold a target that is still writing.
	p.Read(nil)
	var stopErr error
	stop := func() {
		p.abortInput()
		if err := p.owned.stop(); err != nil && !errors.Is(err, os.ErrProcessDone) {
			stopErr = err
			_ = p.cmd.Process.Kill()
		}
	}
	p.closeInput()
	if grace <= 0 || ctx.Err() != nil {
		stop()
	} else {
		timer := time.NewTimer(grace)
		select {
		case <-p.exited:
		case <-timer.C:
			stop()
		case <-ctx.Done():
			stop()
		}
		timer.Stop()
	}
	<-p.exited
	// Whatever the target left running in its group ends with it. The
	// unreaped leader keeps the group's number reserved, so this reaches only
	// the target's own group.
	stop()
	drain := time.NewTimer(outputDrainGrace)
	select {
	case <-p.outputDone:
	case <-drain.C:
		// A descendant that left the group holds the output: stop reading it.
		_ = p.stdout.Close()
		<-p.outputDone
	}
	drain.Stop()
	err := p.owned.reap()
	p.owned.release()
	if p.scopeAttempt != nil {
		p.scopeOutcome = p.scopeAttempt.end()
	}
	code := 0
	var exitErr *exec.ExitError
	switch {
	case err == nil, errors.Is(err, exec.ErrWaitDelay):
		err = nil
	case errors.As(err, &exitErr):
		code, err = exitErr.ExitCode(), nil
	default:
		code = 1
	}
	if err == nil && p.exitErr != nil {
		err = fmt.Errorf("observe target exit: %w", p.exitErr)
	}
	if err == nil && stopErr != nil {
		err = fmt.Errorf("stop target group: %w", stopErr)
	}
	return code, err
}

// Stdout is everything the target wrote to stdout; complete after Finish.
func (p *Interactive) Stdout() string {
	select {
	case <-p.outputDone:
		return p.output.String()
	default:
		return ""
	}
}

// Stderr is what the target has written to stderr so far.
func (p *Interactive) Stderr() string { return p.stderr.String() }

// ScopeUnit returns the systemd scope unit (or slice/unit for a non-default
// slice) holding this interactive target, or "" when running without a scope.
func (p *Interactive) ScopeUnit() string {
	return p.scopeAttempt.scopeRef()
}

// ApplyScopeResult attaches this attempt's finalized memory stats, surviving
// process list, and memory guard description onto r after Finish.
func (p *Interactive) ApplyScopeResult(r *Result) {
	if r == nil {
		return
	}
	if p.scopeOutcome.memoryGuard != "" {
		r.MemoryGuard = p.scopeOutcome.memoryGuard
	}
	if p.scopeOutcome.memory != nil {
		r.Memory = p.scopeOutcome.memory
	}
	if len(p.scopeOutcome.leftRunning) > 0 {
		r.LeftRunning = p.scopeOutcome.leftRunning
	}
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
