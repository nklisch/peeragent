//go:build darwin

package gemini

import "syscall"

const termiosGet = syscall.TIOCGETA
