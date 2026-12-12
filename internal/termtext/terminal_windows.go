//go:build windows

package termtext

import (
	"os"
	"syscall"
)

// enableVirtualTerminal is ENABLE_VIRTUAL_TERMINAL_PROCESSING: the console
// draws escape sequences as colors instead of printing them as ←[0m.
const enableVirtualTerminal = 0x0004

var setConsoleMode = syscall.NewLazyDLL("kernel32.dll").NewProc("SetConsoleMode")

// IsTerminal says f is a console that shows escape sequences as colors,
// turning that on where the console offers it.
func IsTerminal(f *os.File) bool {
	if f == nil {
		return false
	}
	var mode uint32
	handle := syscall.Handle(f.Fd())
	if syscall.GetConsoleMode(handle, &mode) != nil {
		return false
	}
	if mode&enableVirtualTerminal != 0 {
		return true
	}
	ok, _, _ := setConsoleMode.Call(uintptr(handle), uintptr(mode|enableVirtualTerminal))
	return ok != 0
}
