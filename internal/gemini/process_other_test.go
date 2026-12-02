//go:build !unix

package gemini

// Elsewhere the Job Object owns agy; there is no portable liveness probe here.
func processGone(pid int) bool { return true }
