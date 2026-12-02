//go:build linux

package gemini

import "syscall"

const termiosGet, termiosSet = syscall.TCGETS, syscall.TCSETS
