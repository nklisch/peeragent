//go:build darwin

package gemini

import "syscall"

const termiosGet, termiosSet = syscall.TIOCGETA, syscall.TIOCSETA
