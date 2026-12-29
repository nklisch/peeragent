package jobs

import (
	"errors"
	"fmt"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

// Windows has no process groups and no termination signal, so a worker makes
// both for itself: a Job Object that holds it and everything it starts, and an
// event that asks it to stop. Both are named by the worker's PID and start
// time, so neither can be taken for another process's.
var (
	kernel32                  = syscall.NewLazyDLL("kernel32.dll")
	createEvent               = kernel32.NewProc("CreateEventW")
	openEvent                 = kernel32.NewProc("OpenEventW")
	setEvent                  = kernel32.NewProc("SetEvent")
	createJobObject           = kernel32.NewProc("CreateJobObjectW")
	openJobObject             = kernel32.NewProc("OpenJobObjectW")
	assignProcessToJobObject  = kernel32.NewProc("AssignProcessToJobObject")
	terminateJobObject        = kernel32.NewProc("TerminateJobObject")
	queryInformationJobObject = kernel32.NewProc("QueryInformationJobObject")
)

const (
	eventModifyState                = 0x0002
	jobObjectQuery                  = 0x0004
	jobObjectTerminate              = 0x0008
	jobObjectBasicAccounting        = 1
	processQueryLimited             = 0x1000
	stopPoll                        = 50 * time.Millisecond
	errorInvalidParameter           = syscall.Errno(87)
	stoppedWorkerExitCode    uint32 = 1
)

// jobAccounting is JOBOBJECT_BASIC_ACCOUNTING_INFORMATION.
type jobAccounting struct {
	TotalUserTime             int64
	TotalKernelTime           int64
	ThisPeriodTotalUserTime   int64
	ThisPeriodTotalKernelTime int64
	TotalPageFaultCount       uint32
	TotalProcesses            uint32
	ActiveProcesses           uint32
	TotalTerminatedProcesses  uint32
}

// workerObjectNames are in the Global namespace so that a cancel reaches a
// worker started in another logon session, such as one over SSH.
func workerObjectNames(worker ProcessIdentity) (job, stop *uint16, err error) {
	if worker.PID <= 1 || worker.StartTime == "" {
		return nil, nil, errors.New("the worker's start time is unknown")
	}
	base := fmt.Sprintf(`Global\peeragent-worker-%d-%s`, worker.PID, worker.StartTime)
	if job, err = syscall.UTF16PtrFromString(base); err != nil {
		return nil, nil, err
	}
	stop, err = syscall.UTF16PtrFromString(base + "-stop")
	return job, stop, err
}

// AcceptStop lets StopWorker reach this process, a job's worker, and returns a
// channel closed once a stop is asked for. The two handles stay open for the
// worker's life, which is what keeps the names alive. The job does not end its
// processes when it closes: an ordinary exit stops nothing extra. Later calls
// return the first one's channel, since a process has one pair of names.
func AcceptStop() (<-chan struct{}, error) { return acceptStop() }

var acceptStop = sync.OnceValues(func() (<-chan struct{}, error) {
	jobName, stopName, err := workerObjectNames(SelfIdentity())
	if err != nil {
		return nil, err
	}
	job, _, err := createJobObject.Call(0, uintptr(unsafe.Pointer(jobName)))
	if job == 0 || errors.Is(err, syscall.ERROR_ALREADY_EXISTS) {
		return nil, fmt.Errorf("CreateJobObject: %w", err)
	}
	self, err := syscall.GetCurrentProcess()
	if err != nil {
		return nil, err
	}
	if ok, _, err := assignProcessToJobObject.Call(job, uintptr(self)); ok == 0 {
		return nil, fmt.Errorf("AssignProcessToJobObject: %w", err)
	}
	// The event comes last: StopWorker finding it means the job is ready.
	stop, _, err := createEvent.Call(0, 1, 0, uintptr(unsafe.Pointer(stopName)))
	if stop == 0 || errors.Is(err, syscall.ERROR_ALREADY_EXISTS) {
		return nil, fmt.Errorf("CreateEvent: %w", err)
	}
	asked := make(chan struct{})
	go func() {
		if state, err := syscall.WaitForSingleObject(syscall.Handle(stop), syscall.INFINITE); err == nil && state == syscall.WAIT_OBJECT_0 {
			close(asked)
		}
	}()
	return asked, nil
})

// StopWorker asks the worker to stop and waits up to termGrace for it and
// everything it started to exit, then ends what is left of its Job Object. It
// touches only that worker's job: the open process handle keeps the PID from
// being reused while its start time is compared, and nothing is found by name
// of program. A worker already gone is no error.
func StopWorker(worker ProcessIdentity, termGrace, killGrace time.Duration) error {
	jobName, stopName, err := workerObjectNames(worker)
	if err != nil {
		return err
	}
	process, err := syscall.OpenProcess(syscall.SYNCHRONIZE|processQueryLimited, false, uint32(worker.PID))
	if errors.Is(err, errorInvalidParameter) {
		return nil // No process has this PID.
	}
	if err != nil {
		return fmt.Errorf("open job worker %d: %w", worker.PID, err)
	}
	defer syscall.CloseHandle(process)
	if worker.Gone() {
		return nil
	}
	exited := func() bool { return processExited(process, 0) }

	deadline := time.Now().Add(termGrace)
	// A worker registers itself moments before it can be asked to stop.
	var stop uintptr
	for {
		stop, _, err = openEvent.Call(eventModifyState, 0, uintptr(unsafe.Pointer(stopName)))
		if stop != 0 {
			break
		}
		if exited() {
			return nil
		}
		if !time.Now().Before(deadline) {
			return fmt.Errorf("job worker %d is still running: it has no stop event (%w), as when an older peeragent started it. To end that worker and what it started, run this in PowerShell now: taskkill /T /F /PID %d", worker.PID, err, worker.PID)
		}
		time.Sleep(stopPoll)
	}
	defer syscall.CloseHandle(syscall.Handle(stop))
	job, _, err := openJobObject.Call(jobObjectQuery|jobObjectTerminate, 0, uintptr(unsafe.Pointer(jobName)))
	if job == 0 {
		if exited() {
			return nil
		}
		return fmt.Errorf("open the Job Object of job worker %d: %w", worker.PID, err)
	}
	defer syscall.CloseHandle(syscall.Handle(job))

	_, _, setErr := setEvent.Call(stop)
	if waitForStop(process, job, time.Until(deadline)) {
		return nil
	}
	ok, _, err := terminateJobObject.Call(job, uintptr(stoppedWorkerExitCode))
	if waitForStop(process, job, killGrace) {
		return nil
	}
	if ok == 0 {
		return fmt.Errorf("stop job worker %d: SetEvent: %v; TerminateJobObject: %w", worker.PID, setErr, err)
	}
	return fmt.Errorf("stop job worker %d: its processes did not exit after TerminateJobObject", worker.PID)
}

func processExited(process syscall.Handle, timeout time.Duration) bool {
	state, err := syscall.WaitForSingleObject(process, uint32(max(timeout, 0).Milliseconds()))
	return err == nil && state == syscall.WAIT_OBJECT_0
}

// waitForStop reports whether the worker and every process in its job exit in
// time. The job counts a process out just before the process has exited, so an
// empty job alone does not show that the worker is gone. A job that cannot be
// read counts as not empty.
func waitForStop(worker syscall.Handle, job uintptr, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		var info jobAccounting
		ok, _, _ := queryInformationJobObject.Call(job, jobObjectBasicAccounting, uintptr(unsafe.Pointer(&info)), unsafe.Sizeof(info), 0)
		if ok != 0 && info.ActiveProcesses == 0 {
			return processExited(worker, time.Until(deadline))
		}
		if !time.Now().Before(deadline) {
			return false
		}
		time.Sleep(stopPoll)
	}
}
