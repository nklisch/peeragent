//go:build unix

package app

import "syscall"

func execSelf(target string, argv, env []string) error {
	return syscall.Exec(target, argv, env)
}
