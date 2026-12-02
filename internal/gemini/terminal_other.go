//go:build !linux && !darwin && !windows

package gemini

import "os"

func isTerminal(*os.File) bool { return false }

// eraseTyped cannot erase here: the typed text stays.
func eraseTyped(*os.File, int) bool { return false }
