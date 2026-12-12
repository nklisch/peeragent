//go:build linux || darwin

package termtext

import (
	"os"
	"syscall"
	"unsafe"
)

// IsTerminal says f is a terminal that shows escape sequences as colors.
func IsTerminal(f *os.File) bool {
	if f == nil || os.Getenv("TERM") == "dumb" {
		return false
	}
	var state syscall.Termios
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), termiosGet, uintptr(unsafe.Pointer(&state)))
	return errno == 0
}
