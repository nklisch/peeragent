//go:build darwin

package termtext

import "syscall"

const termiosGet = syscall.TIOCGETA
