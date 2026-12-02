//go:build linux || darwin

package gemini

import (
	"fmt"
	"os"
	"syscall"
	"unsafe"
)

// isTerminal says f is a terminal.
func isTerminal(f *os.File) bool {
	var state syscall.Termios
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), termiosGet, uintptr(unsafe.Pointer(&state)))
	return errno == 0
}

// eraseTyped erases the text just typed on terminal out, which took width
// columns and ended with Enter, by moving up over its rows and clearing them.
// It reports false, leaving the text, where out is no terminal that can.
func eraseTyped(out *os.File, width int) bool {
	if !isTerminal(out) || os.Getenv("TERM") == "dumb" {
		return false
	}
	var size struct{ rows, cols, x, y uint16 }
	cols := 80
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, out.Fd(), syscall.TIOCGWINSZ, uintptr(unsafe.Pointer(&size))); errno == 0 && size.cols > 0 {
		cols = int(size.cols)
	}
	rows := max(1, (width+cols-1)/cols)
	for range rows {
		fmt.Fprint(out, "\x1b[1A\r\x1b[2K")
	}
	return true
}
