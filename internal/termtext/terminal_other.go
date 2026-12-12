//go:build !linux && !darwin && !windows

package termtext

import "os"

// IsTerminal is false where peeragent cannot tell: output is stripped.
func IsTerminal(*os.File) bool { return false }
