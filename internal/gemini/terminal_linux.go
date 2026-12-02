//go:build linux

package gemini

import "syscall"

const termiosGet = syscall.TCGETS
