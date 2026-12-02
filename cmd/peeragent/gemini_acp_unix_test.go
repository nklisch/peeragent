//go:build unix

package main

import "testing"

func assertAgentGone(t *testing.T, pid int) { t.Helper(); assertProcessGone(t, pid) }
