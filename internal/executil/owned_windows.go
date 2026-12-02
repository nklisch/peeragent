//go:build windows

package executil

import (
	"errors"
	"fmt"
	"os/exec"
	"sync"
	"syscall"
	"unsafe"
)

// A Windows Job Object owns the launched tree, including a native agent behind
// an npm shim. Forced completion ends only processes assigned to this job.
var kernel32 = syscall.NewLazyDLL("kernel32.dll")
var createJobObject = kernel32.NewProc("CreateJobObjectW")
var assignJobProcess = kernel32.NewProc("AssignProcessToJobObject")
var terminateJobObject = kernel32.NewProc("TerminateJobObject")
var setJobInformation = kernel32.NewProc("SetInformationJobObject")

const (
	jobObjectExtendedLimitInformation = 9
	jobObjectLimitKillOnJobClose      = 0x2000
	// stoppedExitCode is what a stopped tree's processes exit with: a forced
	// stop is never reported as a clean exit.
	stoppedExitCode = 1
)

// jobExtendedLimits is JOBOBJECT_EXTENDED_LIMIT_INFORMATION as laid out on
// 64-bit Windows.
type jobExtendedLimits struct {
	PerProcessUserTimeLimit int64
	PerJobUserTimeLimit     int64
	LimitFlags              uint32
	MinimumWorkingSetSize   uintptr
	MaximumWorkingSetSize   uintptr
	ActiveProcessLimit      uint32
	Affinity                uintptr
	PriorityClass           uint32
	SchedulingClass         uint32
	IoCounters              [6]uint64
	ProcessMemoryLimit      uintptr
	JobMemoryLimit          uintptr
	PeakProcessMemoryUsed   uintptr
	PeakJobMemoryUsed       uintptr
}

func prepareOwnedCommand(cmd *exec.Cmd) {}

func ownProcess(cmd *exec.Cmd) (*ownedCommand, error) { return ownJob(cmd, false) }

// ownProcessTree also makes closing the job end its processes, so a worker
// that dies without stopping its target takes the target's tree with it.
func ownProcessTree(cmd *exec.Cmd) (*ownedCommand, error) { return ownJob(cmd, true) }

func ownJob(cmd *exec.Cmd, killOnClose bool) (*ownedCommand, error) {
	h, _, err := createJobObject.Call(0, 0)
	if h == 0 {
		return nil, fmt.Errorf("CreateJobObject: %w", err)
	}
	closeJob := func() { _ = syscall.CloseHandle(syscall.Handle(h)) }
	if killOnClose && unsafe.Sizeof(uintptr(0)) == 8 {
		limits := jobExtendedLimits{LimitFlags: jobObjectLimitKillOnJobClose}
		ok, _, err := setJobInformation.Call(h, jobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&limits)), unsafe.Sizeof(limits))
		if ok == 0 {
			closeJob()
			return nil, fmt.Errorf("SetInformationJobObject: %w", err)
		}
	}
	process, err := syscall.OpenProcess(0x0100|0x0001|0x00100000, false, uint32(cmd.Process.Pid)) // SET_QUOTA | TERMINATE | SYNCHRONIZE
	if err != nil {
		closeJob()
		return nil, err
	}
	ok, _, err := assignJobProcess.Call(h, uintptr(process))
	if ok == 0 {
		// A short command may have exited between Start and assignment. It
		// needs no cleanup; let Wait collect its real result.
		state, _ := syscall.WaitForSingleObject(process, 0)
		_ = syscall.CloseHandle(process)
		closeJob()
		if state == syscall.WAIT_OBJECT_0 {
			return &ownedCommand{stop: func() error { return nil }, waitExit: func() error { return nil }, reap: cmd.Wait, release: func() {}}, nil
		}
		return nil, fmt.Errorf("AssignProcessToJobObject: %w", err)
	}
	// The handles are closed once, by release; a stop after that is a no-op,
	// never a call on a closed (and possibly reused) handle.
	var mu sync.Mutex
	closed := false
	return &ownedCommand{stop: func() error {
		mu.Lock()
		defer mu.Unlock()
		if closed {
			return nil
		}
		ok, _, err := terminateJobObject.Call(h, stoppedExitCode)
		if ok == 0 {
			return fmt.Errorf("TerminateJobObject: %w", err)
		}
		return nil
	}, waitExit: func() error {
		state, err := syscall.WaitForSingleObject(process, syscall.INFINITE)
		if err != nil {
			return err
		}
		if state != syscall.WAIT_OBJECT_0 {
			return errors.New("wait target: unexpected state")
		}
		return nil
	}, reap: cmd.Wait, release: func() {
		mu.Lock()
		defer mu.Unlock()
		if !closed {
			closed = true
			_ = syscall.CloseHandle(process)
			closeJob()
		}
	}}, nil
}
