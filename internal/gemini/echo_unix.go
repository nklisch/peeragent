//go:build linux || darwin

package gemini

import (
	"os"
	"syscall"
	"unsafe"
)

// withoutEcho turns the terminal's echo off while a sign-in code is typed, so
// the code never shows. ok is false when f is not a terminal.
func withoutEcho(f *os.File) (restore func(), ok bool) {
	var state syscall.Termios
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), termiosGet, uintptr(unsafe.Pointer(&state))); errno != 0 {
		return nil, false
	}
	quiet := state
	quiet.Lflag &^= syscall.ECHO
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), termiosSet, uintptr(unsafe.Pointer(&quiet))); errno != 0 {
		return nil, false
	}
	return func() {
		_, _, _ = syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), termiosSet, uintptr(unsafe.Pointer(&state)))
	}, true
}
