//go:build linux

package termtext

import "syscall"

const termiosGet = syscall.TCGETS
