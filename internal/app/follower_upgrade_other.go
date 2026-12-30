//go:build !unix

package app

import "errors"

func execSelf(string, []string, []string) error {
	return errors.New("in-place follower re-exec is unsupported on this platform")
}
