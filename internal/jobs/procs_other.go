//go:build !linux

package jobs

import "errors"

// olderWriters has no process inventory here: activation needs the caller's
// stated reason that no older peeragent can write this root.
func olderWriters(root, assume string) ([]string, error) {
	if assume != "" {
		return nil, nil
	}
	return nil, errors.New("this platform has no process inventory for activation; pass --assume-no-older-writers REASON after checking every peeragent install")
}
