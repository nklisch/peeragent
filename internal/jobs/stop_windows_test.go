package jobs

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

const stopHelperEnv = "PEERAGENT_STOP_HELPER"

// TestStopWorkerHelper is the worker the tests below stop, or its child.
func TestStopWorkerHelper(t *testing.T) {
	mode := os.Getenv(stopHelperEnv)
	if mode == "" {
		return
	}
	if mode == "child" {
		time.Sleep(time.Minute)
		os.Exit(0)
	}
	var asked <-chan struct{}
	if mode != "unreachable" {
		var err error
		if asked, err = AcceptStop(); err != nil {
			t.Fatal(err)
		}
	}
	child := exec.Command(os.Args[0], "-test.run=^TestStopWorkerHelper$")
	child.Env = append(os.Environ(), stopHelperEnv+"=child")
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	fmt.Printf("child=%d\n", child.Process.Pid)
	if mode == "obeys" {
		<-asked
		_ = child.Process.Kill()
		_ = child.Wait()
		os.Exit(7)
	}
	time.Sleep(time.Minute)
	os.Exit(0)
}

type stopHelper struct {
	cmd      *exec.Cmd
	identity ProcessIdentity
	child    int
}

func startStopHelper(t *testing.T, mode string) stopHelper {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestStopWorkerHelper$")
	cmd.Env = append(os.Environ(), stopHelperEnv+"="+mode)
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	h := stopHelper{cmd: cmd, identity: IdentifyProcess(cmd.Process.Pid)}
	line, err := bufio.NewReader(out).ReadString('\n')
	value, found := strings.CutPrefix(strings.TrimSpace(line), "child=")
	if h.child, _ = strconv.Atoi(value); !found || h.child <= 1 {
		_ = cmd.Process.Kill()
		t.Fatalf("helper said %q: %v", line, err)
	}
	// Held from the start, so the cleanup can only ever end this child.
	child, err := syscall.OpenProcess(syscall.PROCESS_TERMINATE, false, uint32(h.child))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		_ = syscall.TerminateProcess(child, 1)
		_ = syscall.CloseHandle(child)
	})
	return h
}

func (h stopHelper) alive() (worker, child bool) {
	return ProcessExists(h.identity.PID), ProcessExists(h.child)
}

func TestStopWorkerLetsAWorkerStopItself(t *testing.T) {
	h := startStopHelper(t, "obeys")
	if err := StopWorker(h.identity, 10*time.Second, time.Second); err != nil {
		t.Fatal(err)
	}
	if worker, child := h.alive(); worker || child {
		t.Fatalf("still running: worker %t, child %t", worker, child)
	}
	_ = h.cmd.Wait()
	if code := h.cmd.ProcessState.ExitCode(); code != 7 {
		t.Fatalf("worker exit %d: it was ended, not asked", code)
	}
}

// A worker that ignores the request is ended with what it started, and no
// other worker is touched.
func TestStopWorkerEndsOnlyItsOwnTree(t *testing.T) {
	h, bystander := startStopHelper(t, "ignores"), startStopHelper(t, "ignores")
	if err := StopWorker(h.identity, 200*time.Millisecond, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	if ProcessExists(h.identity.PID) {
		t.Fatal("StopWorker returned while the worker was running")
	}
	// The ended child leaves the process table a moment after its job.
	for deadline := time.Now().Add(2 * time.Second); ProcessExists(h.child); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the worker's child outlived it")
		}
	}
	if worker, child := bystander.alive(); !worker || !child {
		t.Fatalf("another worker was touched: worker %t, child %t", worker, child)
	}
	if err := StopWorker(h.identity, time.Second, time.Second); err != nil {
		t.Fatalf("a worker already gone: %v", err)
	}
}

func TestStopWorkerLeavesAReusedPIDAlone(t *testing.T) {
	h := startStopHelper(t, "ignores")
	earlier := h.identity
	earlier.StartTime = "1"
	if err := StopWorker(earlier, 200*time.Millisecond, time.Second); err != nil {
		t.Fatal(err)
	}
	if worker, child := h.alive(); !worker || !child {
		t.Fatalf("the PID's new process was touched: worker %t, child %t", worker, child)
	}
}

// A worker with no stop event, as an older peeragent starts them, is reported
// as running and never half stopped.
func TestStopWorkerReportsAWorkerItCannotReach(t *testing.T) {
	h := startStopHelper(t, "unreachable")
	err := StopWorker(h.identity, 200*time.Millisecond, time.Second)
	if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("/PID %d", h.identity.PID)) {
		t.Fatalf("err = %v", err)
	}
	if worker, child := h.alive(); !worker || !child {
		t.Fatalf("half stopped: worker %t, child %t", worker, child)
	}
}
