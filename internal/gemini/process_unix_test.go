//go:build unix

package gemini

import "syscall"

func processGone(pid int) bool { return syscall.Kill(pid, 0) == syscall.ESRCH }
