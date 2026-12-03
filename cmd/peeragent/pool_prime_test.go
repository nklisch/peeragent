package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/nklisch/peeragent/internal/agypool"
	"github.com/nklisch/peeragent/internal/gemini"
	"github.com/nklisch/peeragent/internal/jobs"
	"github.com/nklisch/peeragent/internal/testsupport/fakeagy"
)

// TestRunPrimeJobNeonAndOpusAndEnv exercises the real RunPrimeJob path against
// fakeagy (no real model call): neon and opus args, effort=low, prompt,
// stripping of inherited PEERAGENT_JOB_* / PEERAGENT_MAILBOX_DIR, pool-root
// pinning, and success result parsing (S5).
func TestRunPrimeJobNeonAndOpusAndEnv(t *testing.T) {
	_, record, store := poolEnvironment(t, fakeagy.Script{
		SessionID: "prime-sess",
		Reply:     "OK.",
	}, "a")
	t.Setenv("PEERAGENT_TEST_HELPER_MAIN", "1")
	// Pollute job/mailbox env vars and point PEERAGENT_AGY_POOL_DIR at a bogus
	// folder so RunPrimeJob must strip the mailbox vars and pin store.Root.
	t.Setenv("PEERAGENT_JOB_ID", "stale-parent-job")
	t.Setenv("PEERAGENT_JOB_DIR", filepath.Join(t.TempDir(), "missing-job-dir"))
	t.Setenv("PEERAGENT_MAILBOX_DIR", filepath.Join(t.TempDir(), "missing-mailbox"))
	t.Setenv(agypool.RootEnv, filepath.Join(t.TempDir(), "wrong-pool"))

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name      string
		group     string
		wantModel string
	}{
		{"gemini neon priming job", gemini.QuotaGroupGemini, "gemini-4-neon"},
		{"non-google opus priming job", gemini.QuotaGroupNonGoogle, "claude-opus-5-5"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_ = os.Remove(record)
			if err := store.RunPrimeJob(context.Background(), exe, "a", tc.group); err != nil {
				t.Fatalf("RunPrimeJob(%s): %v", tc.group, err)
			}
			entries := fakeagy.Read(t, record)
			var gotDir, gotSSH, gotModel, gotEffort, gotPrompt string
			for _, e := range entries {
				switch {
				case e.PID != 0:
					gotDir = fakeagy.GeminiDir(e.Args)
					gotSSH = e.SSHConnection
				case e.Method == "session/set_config_option":
					var p struct {
						ConfigID string `json:"configId"`
						Value    string `json:"value"`
					}
					if json.Unmarshal(e.Params, &p) == nil {
						switch p.ConfigID {
						case "model":
							gotModel = p.Value
						case "thought_level":
							gotEffort = p.Value
						}
					}
				case e.Method == "session/prompt":
					var p struct {
						Prompt []struct{ Text string } `json:"prompt"`
					}
					if json.Unmarshal(e.Params, &p) == nil && len(p.Prompt) > 0 {
						gotPrompt = p.Prompt[0].Text
					}
				}
			}
			if gotDir != store.AccountDir("a") {
				t.Fatalf("gemini-dir = %q, want %q", gotDir, store.AccountDir("a"))
			}
			if gotSSH != poolSSH {
				t.Fatalf("SSH_CONNECTION = %q, want %q", gotSSH, poolSSH)
			}
			// gemini-4-neon is fakeagy's default model so runner skips redundant
			// set_config_option; check both fakeagy (when changed) and the job record.
			if gotModel != "" && gotModel != tc.wantModel {
				t.Fatalf("fakeagy set model = %q, want %q", gotModel, tc.wantModel)
			}
			if tc.wantModel != "gemini-4-neon" && gotModel != tc.wantModel {
				t.Fatalf("fakeagy did not set model to %q (got %q)", tc.wantModel, gotModel)
			}
			if gotEffort != "low" {
				t.Fatalf("effort = %q, want low", gotEffort)
			}
			if gotPrompt != agypool.PrimePrompt {
				t.Fatalf("prompt = %q, want %q", gotPrompt, agypool.PrimePrompt)
			}
			// Verify the recorded peeragent job carries the exact model, effort, and account.
			jobStore := jobs.NewStore(filepath.Join(store.Root, "prime"))
			ids, err := jobStore.ListIDs()
			if err != nil || len(ids) == 0 {
				t.Fatalf("prime job ids: %v %v", ids, err)
			}
			var latest jobs.Job
			for _, id := range ids {
				j, err := jobStore.Load(id)
				if err != nil {
					t.Fatal(err)
				}
				if latest.ID == "" || j.CreatedAt.After(latest.CreatedAt) {
					latest = j
				}
			}
			if latest.Spec.Model != tc.wantModel || latest.Spec.Effort != "low" || !latest.Spec.NoPreamble || latest.Account != "a" {
				t.Fatalf("job record = {model:%q effort:%q noPreamble:%v account:%q}, want {%q low true a}", latest.Spec.Model, latest.Spec.Effort, latest.Spec.NoPreamble, latest.Account, tc.wantModel)
			}
		})
	}
}

// TestRunPrimeJobParsesFailureAndRedactsVerificationURL exercises failure
// result parsing and verifies Google verification URLs are never copied (S5/N1).
func TestRunPrimeJobParsesFailureAndRedactsVerificationURL(t *testing.T) {
	secretURL := "https://accounts.google.com/verify?token=never-copy-this"
	_, _, store := poolEnvironment(t, fakeagy.Script{
		SessionID: "verify-sess",
		Stop:      `PERMISSION_DENIED (code 403): Verify your account to continue.`,
		StopLog:   `{"error":{"code":403,"details":[{"metadata":{"validation_url":"` + secretURL + `"},"reason":"VALIDATION_REQUIRED"}],"message":"Verify your account to continue.","status":"PERMISSION_DENIED"}}`,
	}, "a")
	t.Setenv("PEERAGENT_TEST_HELPER_MAIN", "1")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	err = store.RunPrimeJob(context.Background(), exe, "a", gemini.QuotaGroupGemini)
	if err == nil {
		t.Fatal("expected priming failure on VALIDATION_REQUIRED")
	}
	if err.Error() != "needs verifying" || strings.Contains(err.Error(), secretURL) {
		t.Fatalf("error = %q, want %q without URL", err.Error(), "needs verifying")
	}
}

// TestRunPrimeJobTimeoutCancelsWorkerAndAgy verifies S1 end-to-end: when agy
// hangs during priming, RunPrimeJob's timeout cancels the detached worker and
// kills its agy via `peeragent --cancel JOB`, leaving no running job in the
// index to block later priming.
func TestRunPrimeJobTimeoutCancelsWorkerAndAgy(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("signal-based worker stop test runs on Unix")
	}
	_, record, store := poolEnvironment(t, fakeagy.Script{
		SessionID:  "hung-sess",
		HoldPrompt: true,
		Updates:    []map[string]any{fakeagy.Text("starting hung turn")},
	}, "a")
	t.Setenv("PEERAGENT_TEST_HELPER_MAIN", "1")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	err = store.RunPrimeJob(ctx, exe, "a", gemini.QuotaGroupGemini)
	if err == nil || !strings.Contains(err.Error(), "timed out and was cancelled") {
		t.Fatalf("RunPrimeJob timeout err = %v, want timeout+cancelled", err)
	}

	// Verify the fake agy process actually started and was stopped by --cancel.
	var agyPID int
	for _, entry := range fakeagy.Read(t, record) {
		if entry.PID != 0 {
			agyPID = entry.PID
		}
	}
	if agyPID == 0 {
		t.Fatal("fake agy never started before timeout")
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if syscall.Kill(agyPID, 0) != nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if syscall.Kill(agyPID, 0) == nil {
		t.Fatalf("hung fake agy pid %d is still alive after priming timeout", agyPID)
	}

	// Verify no running job remains in the job index for account a.
	running, err := agypool.RunningJobs()
	if err != nil {
		t.Fatal(err)
	}
	if len(running["a"]) != 0 {
		t.Fatalf("lingering running jobs after timeout cancel: %+v", running["a"])
	}
}
