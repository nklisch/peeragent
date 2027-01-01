//go:build !linux

package executil

func hasUserBus() bool { return false }

func defaultSliceMemoryLimits() (maxBytes, swapBytes uint64, ok bool) { return 0, 0, false }

func scopeCgroupDir(slice, unit string) string { return "" }

func (a *attemptScope) watch() { close(a.doneCh) }

func readCgroupOOMKills(dir string) int { return 0 }

func readCgroupPeakBytes(dir string) uint64 { return 0 }

func readCgroupProcs(dir string) []string { return nil }

func readScopePressureDir(dir string) (float64, float64, bool) { return 0, 0, false }

func readMachinePressureDir(dir string) (float64, bool) { return 0, false }

func currentScopeUnitLinux() string { return "" }

func scopeUnitForPIDLinux(int) string { return "" }

func parentPIDLinux(int) int { return 0 }

func inPeerSliceLinux() bool { return false }

func movePIDToScopeLinux(busctl string, pid int, slice, unit, description string) error { return nil }
