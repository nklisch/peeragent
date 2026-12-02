//go:build !unix

package main

import "testing"

// Elsewhere the Job Object owns agy; there is no portable liveness probe here.
func assertAgentGone(t *testing.T, pid int) {}
