//go:build windows

package gemini

import (
	"os"
	"syscall"
)

var setConsoleMode = syscall.NewLazyDLL("kernel32.dll").NewProc("SetConsoleMode")

const enableEchoInput = 0x0004

// withoutEcho turns the console's echo off while a sign-in code is typed, so
// the code never shows. ok is false when f is not a console.
func withoutEcho(f *os.File) (restore func(), ok bool) {
	handle := syscall.Handle(f.Fd())
	var mode uint32
	if syscall.GetConsoleMode(handle, &mode) != nil {
		return nil, false
	}
	if done, _, _ := setConsoleMode.Call(uintptr(handle), uintptr(mode&^enableEchoInput)); done == 0 {
		return nil, false
	}
	return func() { _, _, _ = setConsoleMode.Call(uintptr(handle), uintptr(mode)) }, true
}
