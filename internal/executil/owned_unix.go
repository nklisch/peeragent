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
	signal  func(int, syscall.Signal) error
}

func (g *ownedGroup) stop() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.reaping {
		return nil
	}
	err := g.signal(-g.pid, syscall.SIGKILL)
	if errors.Is(err, syscall.ESRCH) || groupHoldsOnlyTheExited(err) {
		return nil
	}
	return err
}

// groupHoldsOnlyTheExited says a group signal found nothing left to stop.
// Darwin answers EPERM, not ESRCH, when every member of the group has exited
// and the unreaped leader alone keeps its number; a group of our own,
// started by us, holds nothing else that refuses our signal.
func groupHoldsOnlyTheExited(err error) bool {
	return runtime.GOOS == "darwin" && errors.Is(err, syscall.EPERM)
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
		waitExit: func() error { return waitWithoutReaping(cmd.Process.Pid) },
		reap:     func() error { return group.reap(cmd.Wait) },
		release:  func() {},
	}, nil
}

// ownProcessTree owns a target and everything it starts: its group.
func ownProcessTree(cmd *exec.Cmd) (*ownedCommand, error) { return ownProcess(cmd) }
