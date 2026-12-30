//go:build unix

package jobs

import "syscall"

func ProcessExists(pid int) bool {
	if pid <= 1 {
		return false
	}
	exists, known, _ := processStatus(pid)
	return !known || exists
}

// processStatus distinguishes confirmed absence (ESRCH or zombie/dead) from
// unknown probe failures so an unreadable or restricted environment never
// counts as proof that a live worker exited.
func processStatus(pid int) (exists bool, known bool, detail string) {
	if pid <= 1 {
		return false, false, "invalid_pid"
	}
	err := syscall.Kill(pid, 0)
	if err == nil || err == syscall.EPERM {
		if processExited(pid) {
			return false, true, "zombie_or_dead"
		}
		return true, true, "alive"
	}
	if err == syscall.ESRCH {
		return false, true, "esrch"
	}
	return false, false, err.Error()
}
