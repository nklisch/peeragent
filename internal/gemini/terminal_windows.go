//go:build windows

package gemini

import (
	"os"
	"syscall"
)

// isTerminal says f is a console.
func isTerminal(f *os.File) bool {
	var mode uint32
	return syscall.GetConsoleMode(syscall.Handle(f.Fd()), &mode) == nil
}

// eraseTyped leaves the typed text: a console need not take the escapes that
// erase it.
func eraseTyped(*os.File, int) bool { return false }
