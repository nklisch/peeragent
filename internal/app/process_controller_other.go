//go:build !windows

package app

import (
	"fmt"
	"time"

	"github.com/nklisch/peeragent/internal/jobs"
)

func (processController) TerminateAndWait(identity jobs.ProcessIdentity, termGrace, killGrace time.Duration) error {
	pid := identity.PID
	if pid <= 1 || identity.StartTime == "" || identity.Gone() {
		return nil
	}

	termErr := jobs.SignalProcessGroup(pid, jobs.TerminateSignal())
	if !jobs.ProcessGroupExists(pid) {
		return nil
	}
	if waitForProcessGroupExit(pid, termGrace) {
		return nil
	}

	if identity.Gone() {
		return nil
	}
	killErr := jobs.SignalProcessGroup(pid, jobs.KillSignal())
	if !jobs.ProcessGroupExists(pid) {
		return nil
	}
	if waitForProcessGroupExit(pid, killGrace) {
		return nil
	}
	if killErr != nil {
		return fmt.Errorf("terminate process group %d: TERM: %v; KILL: %w", pid, termErr, killErr)
	}
	return fmt.Errorf("terminate process group %d: did not exit after TERM/KILL", pid)
}

func waitForProcessGroupExit(pid int, timeout time.Duration) bool {
	if !jobs.ProcessGroupExists(pid) {
		return true
	}
	if timeout <= 0 {
		return !jobs.ProcessGroupExists(pid)
	}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if !jobs.ProcessGroupExists(pid) {
			return true
		}
		time.Sleep(50 * time.Millisecond)
	}
	return !jobs.ProcessGroupExists(pid)
}
