package executil

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"sync"
	"time"
)

// outputDrainGrace bounds how long a finished target's output may stay open,
// held by a descendant, before its owned group is stopped.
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
	// OnStdoutLine receives each complete stdout line, without its newline,
	// on the one reading goroutine, in order.
	OnStdoutLine func([]byte)
}

// Interactive is a started target. The adapter writes to Stdin while one
// goroutine reads stdout; the process runs in its own group (a Job Object on
// Windows), owned exactly as observed runs are: it is stopped as a group and
// reaped only by Finish.
type Interactive struct {
	Stdin io.WriteCloser

	cmd        *exec.Cmd
	owned      *ownedCommand
	stderr     lockedBuffer
	stdout     bytes.Buffer
	stdoutDone chan struct{}
	exited     chan struct{}
	writeMu    sync.Mutex
	finishOnce sync.Once
	exitCode   int
	finishErr  error
}

// StartInteractive starts the target with the job environment and the
// terminal-control variables removed, as OSRunner does.
func StartInteractive(ctx context.Context, opts InteractiveOptions) (*Interactive, error) {
	// Cancellation is the adapter's: it may need to tell the target first.
	cmd, err := commandContext(context.Background(), opts.Name, opts.Args)
	if err != nil {
		return nil, fmt.Errorf("run %s: %w", opts.Name, err)
	}
	cmd.Dir = opts.CWD
	cmd.Env = append(jobEnvironment(ctx, targetEnvironment(cmd.Environ(), opts.KeepTerminalEnv)), opts.Env...)
	prepareOwnedCommand(cmd)
	// A descendant holding stderr cannot hold the reap past this.
	cmd.WaitDelay = outputDrainGrace
	p := &Interactive{cmd: cmd, stdoutDone: make(chan struct{}), exited: make(chan struct{})}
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
		return nil, fmt.Errorf("run %s: %w", opts.Name, err)
	}
	owned, err := ownProcess(cmd)
	if err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return nil, fmt.Errorf("own target process: %w", err)
	}
	p.Stdin, p.owned = stdin, owned
	go func() {
		_ = owned.waitExit()
		close(p.exited)
	}()
	go p.readStdout(stdout, opts.OnStdoutLine)
	return p, nil
}

func (p *Interactive) readStdout(stdout io.Reader, onLine func([]byte)) {
	defer close(p.stdoutDone)
	reader := bufio.NewReaderSize(stdout, 64*1024)
	for {
		line, err := reader.ReadBytes('\n')
		p.stdout.Write(line)
		line = bytes.TrimRight(line, "\r\n")
		if len(line) > 0 && onLine != nil {
			onLine(line)
		}
		if err != nil {
			return
		}
	}
}

// WriteLine writes one line to the target's stdin; concurrent callers do not
// interleave.
func (p *Interactive) WriteLine(line []byte) error {
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	_, err := p.Stdin.Write(append(line, '\n'))
	return err
}

// OutputClosed is closed once the target's stdout has ended.
func (p *Interactive) OutputClosed() <-chan struct{} { return p.stdoutDone }

// Exited is closed once the target process has exited; it is not yet reaped.
func (p *Interactive) Exited() <-chan struct{} { return p.exited }

// Stop ends the target's whole owned group. It is a no-op once Finish reaps.
func (p *Interactive) Stop() error { return p.owned.stop() }

// Finish closes stdin, which ends a well-behaved target, and waits up to grace
// for it to exit before stopping its group. Output a descendant still holds is
// given outputDrainGrace, then the group is stopped. It reaps the target and
// returns its exit code; later calls return the first result.
func (p *Interactive) Finish(grace time.Duration) (int, error) {
	p.finishOnce.Do(func() { p.exitCode, p.finishErr = p.finish(grace) })
	return p.exitCode, p.finishErr
}

func (p *Interactive) finish(grace time.Duration) (int, error) {
	p.writeMu.Lock()
	_ = p.Stdin.Close()
	p.writeMu.Unlock()
	timer := time.NewTimer(grace)
	select {
	case <-p.exited:
	case <-timer.C:
		_ = p.owned.stop()
		<-p.exited
	}
	timer.Stop()
	select {
	case <-p.stdoutDone:
	case <-time.After(outputDrainGrace):
		_ = p.owned.stop()
	}
	err := p.owned.reap()
	p.owned.release()
	<-p.stdoutDone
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
	return code, err
}

// Stdout is everything the target wrote to stdout; complete after Finish.
func (p *Interactive) Stdout() string {
	select {
	case <-p.stdoutDone:
		return p.stdout.String()
	default:
		return ""
	}
}

// Stderr is what the target has written to stderr so far.
func (p *Interactive) Stderr() string { return p.stderr.String() }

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
