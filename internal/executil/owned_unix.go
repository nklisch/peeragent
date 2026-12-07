//go:build linux || darwin

package executil

import (
	"errors"
	"os/exec"
	"runtime"
	"sync"
	"syscall"
)

func prepareOwnedCommand(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
}

// The unreaped leader reserves its PID and group number, even after exit. The
// same lock revokes group signalling before Wait can reap it and allow reuse.
type ownedGroup struct {
	mu      sync.Mutex
	pid     int
	reaping bool
	// exited is set once the leader's exit has been observed.
	exited bool
	signal func(int, syscall.Signal) error
}

func (g *ownedGroup) stop() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.reaping {
		return nil
	}
	err := g.signal(-g.pid, syscall.SIGKILL)
	if errors.Is(err, syscall.ESRCH) || signalFoundNothing(runtime.GOOS, g.exited, err) {
		return nil
	}
	return err
}

// signalFoundNothing says a group signal's error means nothing was left to
// stop. Darwin answers EPERM, not ESRCH, when the group holds only its exited,
// unreaped leader. Before the leader's exit is observed, EPERM is a real
// refusal: the caller falls back to killing the leader and reports it.
func signalFoundNothing(goos string, leaderExited bool, err error) bool {
	return goos == "darwin" && leaderExited && errors.Is(err, syscall.EPERM)
}

// observeExit waits for the leader's exit without reaping it, and records it.
func (g *ownedGroup) observeExit() error {
	err := waitWithoutReaping(g.pid)
	g.mu.Lock()
	g.exited = true
	g.mu.Unlock()
	return err
}

func (g *ownedGroup) reap(wait func() error) error {
	g.mu.Lock()
	g.reaping = true
	g.mu.Unlock()
	return wait()
}

func ownProcess(cmd *exec.Cmd) (*ownedCommand, error) {
	group := &ownedGroup{pid: cmd.Process.Pid, signal: syscall.Kill}
	return &ownedCommand{
		stop:     group.stop,
		waitExit: group.observeExit,
		reap:     func() error { return group.reap(cmd.Wait) },
		release:  func() {},
	}, nil
}

// ownProcessTree owns a target and everything it starts: its group.
func ownProcessTree(cmd *exec.Cmd) (*ownedCommand, error) { return ownProcess(cmd) }
