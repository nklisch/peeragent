//go:build !linux && !darwin && !windows

package jobs

func bootID() string                  { return "" }
func processStartTime(pid int) string { return "" }
func pidNamespace(int) string         { return "" }
func selfPIDNamespace() string        { return "" }
func inNestedPIDNamespace() bool      { return false }
