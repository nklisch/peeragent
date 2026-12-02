package executil

import (
	"errors"
	"os"
	"os/exec"
)

// OwnedGroup is a command started with everything it starts: its own process
// group (a Job Object on Windows), stopped only by the handle its start
// recorded, never by name or number found later.
type OwnedGroup struct {
	cmd     *exec.Cmd
	owned   *ownedCommand
	exited  chan struct{}
	exitErr error
}

// StartOwned starts cmd in a group of its own. The caller sets cmd's streams
// and WaitDelay; cmd's context must not cancel it (Stop does).
func StartOwned(cmd *exec.Cmd) (*OwnedGroup, error) {
	prepareOwnedCommand(cmd)
	cmd.Cancel = nil
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	owned, err := ownProcessTree(cmd)
	if err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return nil, err
	}
	g := &OwnedGroup{cmd: cmd, owned: owned, exited: make(chan struct{})}
	go func() {
		g.exitErr = owned.waitExit()
		close(g.exited)
	}()
	return g, nil
}

// Exited is closed once the started process exits; it is not yet reaped.
func (g *OwnedGroup) Exited() <-chan struct{} { return g.exited }

// Stop ends the whole group. It is a no-op once Reap runs.
func (g *OwnedGroup) Stop() error {
	if err := g.owned.stop(); err != nil && !errors.Is(err, os.ErrProcessDone) {
		_ = g.cmd.Process.Kill()
		return err
	}
	return nil
}

// Reap waits for the process to exit, ends whatever it left in its group,
// and returns its exit as cmd.Wait does.
func (g *OwnedGroup) Reap() error {
	<-g.exited
	_ = g.Stop()
	err := g.owned.reap()
	g.owned.release()
	if errors.Is(err, exec.ErrWaitDelay) {
		err = nil
	}
	if err == nil && g.exitErr != nil {
		return g.exitErr
	}
	return err
}
