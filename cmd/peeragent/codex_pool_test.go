package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nklisch/peeragent/internal/codexpool"
	"github.com/nklisch/peeragent/internal/result"
	"github.com/nklisch/peeragent/internal/testsupport/fakecodex"
)

func fakeCodexPoolMain() {
	home := os.Getenv("CODEX_HOME")
	if record := os.Getenv("PEERAGENT_FAKE_CODEX_RECORD"); record != "" {
		rec := map[string]any{"args": os.Args[1:], "codex_home": home}
		if len(os.Args) > 1 && os.Args[1] == "exec" {
			prompt, err := io.ReadAll(os.Stdin)
			if err != nil {
				panic(err)
			}
			rec["prompt"] = string(prompt)
		}
		line, _ := json.Marshal(rec)
		if f, err := os.OpenFile(record, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600); err == nil {
			_, _ = f.Write(append(line, '\n'))
			_ = f.Close()
		}
	}
	if len(os.Args) < 2 {
		os.Exit(2)
	}
	switch os.Args[1] {
	case "login":
		if len(os.Args) >= 3 && os.Args[2] == "status" {
			if _, err := os.Stat(filepath.Join(home, "auth.json")); err == nil {
				fmt.Println("Logged in using ChatGPT")
				os.Exit(0)
			}
			fmt.Println("Not logged in")
			os.Exit(1)
		}
		if slices.Contains(os.Args[2:], "--device-auth") {
			fmt.Print(fakecodex.DeviceOutput)
		}
		_ = os.MkdirAll(home, 0o700)
		_ = os.WriteFile(filepath.Join(home, "auth.json"), []byte(`{"fake":"token"}`+"\n"), 0o600)
		fmt.Println("\x1b[32mLogged in successfully\x1b[0m")
		os.Exit(0)
	case "app-server":
		fakeCodexPoolAppServer(home)
	case "exec":
		accountName := filepath.Base(home)
		fmt.Printf(`{"type":"thread.started","thread_id":"codex-sess-%s"}`+"\n", accountName)
		if os.Getenv("PEERAGENT_FAKE_LIMIT_ACCOUNT") == accountName {
			fmt.Println(`{"type":"error","message":"You've hit your usage limit. Try again in 5 hours."}`)
			fmt.Println(`{"type":"turn.failed","error":{"message":"You've hit your usage limit. Try again in 5 hours."}}`)
			os.Exit(1)
		}
		fmt.Printf(`{"type":"item.completed","item":{"type":"agent_message","text":"completed on %s"}}`+"\n", accountName)
		fmt.Println(`{"type":"turn.completed"}`)
		os.Exit(0)
	default:
		os.Exit(0)
	}
}

func fakeCodexPoolAppServer(home string) {
	acct := filepath.Base(home)
	used5h, used7d := 25.0, 15.0
	if acct == "b" {
		used5h, used7d = 10.0, 5.0
	}
	reset5h := time.Now().UTC().Add(3 * time.Hour).Unix()
	reset7d := time.Now().UTC().Add(5 * 24 * time.Hour).Unix()
	dec := json.NewDecoder(os.Stdin)
	enc := json.NewEncoder(os.Stdout)
	for {
		var req struct {
			ID     *int   `json:"id"`
			Method string `json:"method"`
		}
		if err := dec.Decode(&req); err != nil {
			os.Exit(0)
		}
		if req.ID == nil {
			continue
		}
		switch req.Method {
		case "initialize":
			_ = enc.Encode(map[string]any{"id": *req.ID, "result": map[string]any{"codexHome": home}})
		case "account/read":
			_ = enc.Encode(map[string]any{
				"id": *req.ID,
				"result": map[string]any{
					"account":            map[string]any{"type": "chatgpt", "email": acct + "@example.com", "planType": "pro"},
					"requiresOpenaiAuth": true,
				},
			})
		case "account/rateLimits/read":
			_ = enc.Encode(map[string]any{
				"id": *req.ID,
				"result": map[string]any{
					"ordinaryUsageAllowed": true,
					"rateLimits": map[string]any{
						"limitId":   "codex",
						"primary":   map[string]any{"usedPercent": used5h, "windowDurationMins": 300, "resetsAt": reset5h},
						"secondary": map[string]any{"usedPercent": used7d, "windowDurationMins": 10080, "resetsAt": reset7d},
						"planType":  "pro",
					},
				},
			})
		default:
			_ = enc.Encode(map[string]any{"id": *req.ID, "error": map[string]any{"code": -32601, "message": "unknown"}})
		}
	}
}

func codexPoolEnv(t *testing.T) (cwd, record string, store codexpool.Store) {
	t.Helper()
	root := t.TempDir()
	cwd = filepath.Join(root, "repo")
	if err := os.MkdirAll(cwd, 0o755); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(root, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	name := "codex"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	content, err := os.ReadFile(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, name), content, 0o755); err != nil {
		t.Fatal(err)
	}
	store = codexpool.New(filepath.Join(root, "codex-pool"))
	record = filepath.Join(root, "codex-calls.jsonl")
	t.Setenv("PEERAGENT_STATE_DIR", filepath.Join(root, "state"))
	t.Setenv("PEERAGENT_CODEX_POOL_DIR", store.Root)
	t.Setenv("CODEX_HOME", filepath.Join(root, "empty-default-codex"))
	t.Setenv("PEERAGENT_FAKE_CODEX_POOL", "1")
	t.Setenv("PEERAGENT_FAKE_CODEX_RECORD", record)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("PEERAGENT_TEST_HELPER_MAIN", "1")
	return cwd, record, store
}

func codexPoolCLI(t *testing.T, args ...string) string {
	t.Helper()
	cmd := exec.Command(os.Args[0], append([]string{"codex-pool"}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("codex-pool %v: %v\n%s", args, err, out)
	}
	return string(out)
}

func TestCodexPoolAddStatusAndHandOn(t *testing.T) {
	cwd, record, store := codexPoolEnv(t)

	// 1. `add` creates an account home and starts `codex login`, verified via stand-in binary.
	addA := codexPoolCLI(t, "add", "a")
	if !strings.Contains(addA, "Added a: signed in and working.") {
		t.Fatalf("add a output:\n%s", addA)
	}
	addB := codexPoolCLI(t, "add", "b")
	if !strings.Contains(addB, "Added b: signed in and working.") {
		t.Fatalf("add b output:\n%s", addB)
	}
	if _, err := os.Stat(store.ManagedAccountDir("a")); err != nil {
		t.Fatalf("account a home missing: %v", err)
	}
	if _, err := os.Stat(store.ManagedAccountDir("b")); err != nil {
		t.Fatalf("account b home missing: %v", err)
	}
	recBytes, err := os.ReadFile(record)
	if err != nil || !strings.Contains(string(recBytes), `"args":["login"]`) {
		t.Fatalf("stand-in codex did not record login args: %v\n%s", err, recBytes)
	}

	// 2. `status` lists both accounts with usage and reset times.
	statusText := codexPoolCLI(t, "status")
	for _, want := range []string{"a", "b", "Weekly", "5-hour", "resets"} {
		if !strings.Contains(statusText, want) {
			t.Fatalf("status missing %q:\n%s", want, statusText)
		}
	}
	statusJSON := codexPoolCLI(t, "status", "--json")
	var status codexpool.Status
	if err := json.Unmarshal([]byte(statusJSON), &status); err != nil {
		t.Fatalf("status --json parse: %v\n%s", err, statusJSON)
	}
	if len(status.Accounts) != 2 || status.Accounts[0].Name != "a" || status.Accounts[1].Name != "b" {
		t.Fatalf("status accounts = %+v", status.Accounts)
	}

	// 3. A job meeting a usage-limit stop on account A continues on account B.
	t.Setenv("PEERAGENT_FAKE_LIMIT_ACCOUNT", "a")
	res := cliResult(t, cwd, "--agent", "codex", "--model", "luna", "do work")
	if res.Status != result.StatusSuccess {
		t.Fatalf("expected success after hand-on, got %+v", res)
	}
	if res.Metadata.Account != "b" || res.Metadata.SessionAccount != "b" {
		t.Fatalf("expected metadata.account=b (pool name only), got %+v", res.Metadata)
	}
	if len(res.Metadata.Attempts) != 2 || res.Metadata.Attempts[0].Account != "a" || res.Metadata.Attempts[0].Outcome != "quota" || res.Metadata.Attempts[1].Account != "b" || res.Metadata.Attempts[1].Outcome != "success" {
		t.Fatalf("attempts = %+v", res.Metadata.Attempts)
	}
	if !res.Metadata.Attempts[0].ResetsAt.Equal(res.Metadata.Attempts[0].FinishedAt) {
		t.Fatal("five-hour account limit delayed a ready pool")
	}
	if err := json.Unmarshal([]byte(codexPoolCLI(t, "status", "--json")), &status); err != nil || !status.Groups[0].FirstBack.Equal(status.Now) {
		t.Fatal("pool should report immediate placement", err)
	}
	if strings.Contains(res.Metadata.Account, "@") || strings.Contains(res.Metadata.Account, "/") {
		t.Fatalf("metadata.account leaked non-pool identifier: %q", res.Metadata.Account)
	}
}

// Run where its output is no terminal (a pipe, a log, an agent's shell),
// `codex-pool add` and `login` print Codex's sign-in address and code as plain
// lines, with no terminal escapes.
func TestCodexPoolDeviceSignInPrintsPlainText(t *testing.T) {
	codexPoolEnv(t)
	for _, args := range [][]string{{"add", "c", "--device-auth"}, {"login", "c", "--device-auth"}} {
		out := codexPoolCLI(t, args...)
		if strings.ContainsRune(out, 0x1b) || strings.Contains(out, "[0m") {
			t.Fatalf("codex-pool %v printed terminal escapes:\n%q", args, out)
		}
		for _, line := range []string{"   " + fakecodex.DeviceLink + "\n", "   " + fakecodex.UserCode + "\n", "Logged in successfully\n", "c: signed in and working."} {
			if !strings.Contains(out, line) {
				t.Fatalf("codex-pool %v lacks %q:\n%s", args, line, out)
			}
		}
	}
}

func TestCodexPoolAutoAdoptsExistingSignIn(t *testing.T) {
	_, _, store := codexPoolEnv(t)
	existing := t.TempDir()
	if err := os.WriteFile(filepath.Join(existing, "auth.json"), []byte(`{"fake":"existing"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CODEX_HOME", existing)

	out := codexPoolCLI(t, "status", "--json")
	var status codexpool.Status
	if err := json.Unmarshal([]byte(out), &status); err != nil {
		t.Fatalf("status --json: %v\n%s", err, out)
	}
	if len(status.Accounts) != 1 || status.Accounts[0].Name != codexpool.DefaultAccountName || !status.Accounts[0].ExternalHome {
		t.Fatalf("expected existing sign-in adopted as default external home, got %+v", status.Accounts)
	}
	cfg, _, err := store.Load()
	if err != nil || len(cfg.Accounts) != 1 || cfg.Accounts[0].Home != existing {
		t.Fatalf("pool.json = %+v (err=%v), want Home=%s", cfg.Accounts, err, existing)
	}
}

func TestCodexPoolRefreshOneAndAll(t *testing.T) {
	codexPoolEnv(t)
	codexPoolCLI(t, "add", "a")
	codexPoolCLI(t, "add", "b")
	if got := codexPoolCLI(t, "refresh", "b"); strings.TrimSpace(got) != "Refreshed b" {
		t.Fatal("refresh did not select one account")
	}
	if got := codexPoolCLI(t, "refresh"); !strings.Contains(got, "Refreshed a") || !strings.Contains(got, "Refreshed b") {
		t.Fatal("refresh did not visit both accounts")
	}
}

func TestCodexPoolPinnedStopReportsImmediatePoolReturn(t *testing.T) {
	cwd, _, store := codexPoolEnv(t)
	codexPoolCLI(t, "add", "a")
	codexPoolCLI(t, "add", "b")
	t.Setenv("PEERAGENT_FAKE_LIMIT_ACCOUNT", "a")
	before := time.Now()
	launched := cliResult(t, cwd, "--async", "--agent", "codex", "--model", "luna", "--account", "a", "do work")
	res := cliResult(t, cwd, "--wait", launched.Metadata.JobID)
	at := res.Metadata.UsageResetsAt
	if res.Status != result.StatusUsageLimited || at == nil || at.Before(before) || at.After(time.Now().Add(time.Second)) || !strings.Contains(res.Summary, "pool can resume now on b") || !strings.Contains(res.Summary, "resets at "+at.Format(time.RFC3339)) {
		t.Fatalf("expected a pinned stop with immediate pool return, got %s, %v", res.Status, at)
	}
	if len(res.Metadata.Attempts) != 1 || res.Metadata.Attempts[0].ResetsAt.After(*at) {
		t.Fatal("attempt reported the account deadline")
	}
	events, err := store.RecentEvents(20)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range events {
		if e.Kind == codexpool.EventHeld && e.Account == "a" && e.Until.Equal(e.At) {
			return
		}
	}
	t.Fatal("missing immediate pool return on hold")
}

func TestCodexQuotaKeepsLatestAssignment(t *testing.T) {
	for _, tc := range []struct {
		name    string
		briefs  []string
		message string
		unread  bool
	}{
		{"replacement", []string{"Doors assignment", "Buildings assignment"}, "", false},
		{"three assignments", []string{"Doors assignment", "Buildings assignment", "Bridges assignment"}, "", false},
		{"message only", []string{"Doors assignment", "Buildings assignment"}, "check the roof first", false},
		{"unread messages", []string{"Doors assignment", "Buildings assignment"}, "check the roof first", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cwd, record, _ := codexPoolEnv(t)
			codexPoolCLI(t, "add", "a")
			codexPoolCLI(t, "add", "b")
			file := filepath.Join(cwd, "brief")
			var res result.Result
			for i, brief := range tc.briefs {
				if err := os.WriteFile(file, []byte(brief), 0o600); err != nil {
					t.Fatal(err)
				}
				args := []string{"--agent", "codex", "--model", "luna", "--account", "a"}
				if i > 0 {
					args = []string{"--resume", res.Metadata.JobID}
				}
				if i == len(tc.briefs)-1 && tc.message == "" {
					t.Setenv("PEERAGENT_FAKE_LIMIT_ACCOUNT", "a")
				}
				res = cliResult(t, cwd, append(args, "--prompt-file", file)...)
			}
			if tc.message != "" {
				t.Setenv("PEERAGENT_FAKE_LIMIT_ACCOUNT", "a")
				if tc.unread {
					cliResultTell(t, cwd, res.Metadata.JobID, tc.message)
					launched := cliResult(t, cwd, "--resume-unread", res.Metadata.JobID)
					res = cliResult(t, cwd, "--wait", launched.Metadata.JobID)
				} else {
					res = cliResult(t, cwd, "--resume", res.Metadata.JobID, tc.message)
				}
			}
			if attempts := res.Metadata.Attempts; len(attempts) != 2 || attempts[0].Outcome != "quota" || attempts[1].Account != "b" || attempts[1].Outcome != "success" {
				t.Fatalf("attempts: %+v", attempts)
			}
			data, err := os.ReadFile(record)
			if err != nil {
				t.Fatal(err)
			}
			var prompt string
			for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
				var call struct{ Prompt string }
				if err := json.Unmarshal([]byte(line), &call); err != nil {
					t.Fatal(err)
				}
				if call.Prompt != "" {
					prompt = call.Prompt
				}
			}
			for i, brief := range tc.briefs {
				want := 0
				if i == len(tc.briefs)-1 {
					want = 1
				}
				if strings.Count(prompt, brief) != want {
					t.Fatalf("want %d copies of %q in handoff:\n%s", want, brief, prompt)
				}
			}
			if !strings.Contains(prompt, tc.message) {
				t.Fatalf("lost message: %s", prompt)
			}
		})
	}
}
