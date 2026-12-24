package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// holdAsAnotherProcess holds the lock as another live process would: its
// kernel lock is on a descriptor of its own, and its owner file names a
// process that is running.
func holdAsAnotherProcess(t *testing.T, path string) (release func()) {
	t.Helper()
	guard, err := os.OpenFile(path+".guard", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := tryLockFile(guard); err != nil || !ok {
		t.Fatalf("hold the guard: %v %v", ok, err)
	}
	owner, _ := json.Marshal(lockOwner{IdentifyProcess(os.Getppid()), "agy-pool serve"})
	if err := os.WriteFile(path, owner, 0o600); err != nil {
		t.Fatal(err)
	}
	return func() {
		_ = os.Remove(path)
		_ = guard.Close()
	}
}

func TestAPatientWaitOutlastsAHolderTheUsualWaitGivesUpOn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pool.lock")
	release := holdAsAnotherProcess(t, path)
	patient := make(chan error, 1)
	go func() {
		patient <- WithFileLockPatient(context.Background(), path, time.Minute, func() error { return nil })
	}()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	cancelled := make(chan error, 1)
	go func() {
		cancelled <- WithFileLockPatient(ctx, path, time.Minute, func() error { return nil })
	}()

	err := WithFileLock(path, func() error { return nil })
	if !errors.Is(err, ErrLockBusy) {
		t.Fatalf("usual wait: %v", err)
	}
	for _, want := range []string{"timed out after 5s", fmt.Sprintf("held by pid %d (agy-pool serve) for ", os.Getppid())} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("%q does not say %q", err, want)
		}
	}
	if err := <-cancelled; !errors.Is(err, ErrLockBusy) {
		t.Errorf("a cancelled wait went on: %v", err)
	}
	select {
	case err := <-patient:
		t.Fatalf("the patient wait ended while the lock was held: %v", err)
	default:
	}
	release()
	if err := <-patient; err != nil {
		t.Fatalf("patient wait: %v", err)
	}
}

func TestAPatientWaitFailsSoonOnALockItsOwnProcessHolds(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pool.lock")
	started := time.Now()
	err := WithFileLock(path, func() error {
		return WithFileLockPatient(context.Background(), path, 2*time.Minute, func() error { return nil })
	})
	if err == nil || errors.Is(err, ErrLockBusy) || !strings.Contains(err.Error(), "this process holds it") {
		t.Fatalf("nested lock: %v", err)
	}
	if took := time.Since(started); took > time.Minute {
		t.Fatalf("took %s", took)
	}
}

func TestAReadWithoutTheLockSeesEveryWriter(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pool.lock")
	nothing := func() error { return nil }
	if ReadWithoutLock(path, nothing) {
		t.Fatal("trusted a pool no writer has marked")
	}
	if err := WithFileLock(path, nothing); err != nil {
		t.Fatal(err)
	}
	if !ReadWithoutLock(path, nothing) {
		t.Fatal("control: a quiet lock should read without it")
	}
	if ReadWithoutLock(path, func() error { return WithFileLock(path, nothing) }) {
		t.Fatal("missed a write that began and ended during the read")
	}
	release := holdAsAnotherProcess(t, path)
	defer release()
	if ReadWithoutLock(path, nothing) {
		t.Fatal("missed a writer at work")
	}
}

func TestALockSaysWhatItsProcessDoesWithoutThePrompt(t *testing.T) {
	for want, args := range map[string][]string{
		"job 20261224T051721Z-b34c4a36": {"peeragent", "--job-run", "20261224T051721Z-b34c4a36", "--cwd", "/x"},
		"agy-pool serve":                {"peeragent", "agy-pool", "serve", "--port", "4319"},
		"":                              {"peeragent", "--agent", "codex", "a private prompt"},
	} {
		if got := describeProcess(args); got != want {
			t.Errorf("%v: %q, want %q", args, got, want)
		}
	}
}
