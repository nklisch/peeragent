package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nklisch/peeragent/internal/agypool"
	"github.com/nklisch/peeragent/internal/gemini"
	"github.com/nklisch/peeragent/internal/jobs"
	"github.com/nklisch/peeragent/internal/result"
	"github.com/nklisch/peeragent/internal/testsupport/fakeagy"
)

const (
	poolSSH   = "127.0.0.1 0 127.0.0.1 0"
	neonQuota = "RESOURCE_EXHAUSTED (code 429): Individual quota reached. Please upgrade your subscription to increase your limits. Resets in 4h0m0s."
	poolTask  = "a task for the pool"
)

// poolEnvironment is the fake agy with a pool of throwaway accounts, each a
// folder of its own, in priority order.
func poolEnvironment(t *testing.T, script fakeagy.Script, names ...string) (string, string, agypool.Store) {
	t.Helper()
	cwd, record := fakeAgyEnvironment(t, script)
	t.Setenv("SSH_CONNECTION", "")
	store := agypool.New(filepath.Join(cwd, "agy-pool"))
	t.Setenv(agypool.RootEnv, store.Root)
	// The desktop's notifier stays quiet for throwaway pools.
	if err := store.Update(time.Now(), func(cfg *agypool.Config, _ *agypool.State) ([]agypool.Event, error) {
		cfg.NotificationsOff = true
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}
	for i, name := range names {
		if err := store.Prepare(name); err != nil {
			t.Fatal(err)
		}
		if err := store.Update(time.Now(), func(cfg *agypool.Config, _ *agypool.State) ([]agypool.Event, error) {
			cfg.Accounts = append(cfg.Accounts, agypool.Account{Name: name, Priority: i, Enabled: true, Automatic: true})
			return nil, nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	return cwd, record, store
}

// starts are the fake agy processes a test's job attempts started, with the
// prompt each was sent. An agy started only to test an account or read its
// quota (its log is peeragent-test.log) is left out.
type start struct {
	account, ssh, prompt, resumed string
}

func starts(t *testing.T, record string) []start {
	t.Helper()
	if _, err := os.Stat(record); os.IsNotExist(err) {
		return nil
	}
	var out []start
	probe := false
	for _, entry := range fakeagy.Read(t, record) {
		switch {
		case entry.PID != 0:
			probe = strings.HasSuffix(strings.Join(entry.Args, " "), "peeragent-test.log")
			if !probe {
				out = append(out, start{account: filepath.Base(fakeagy.GeminiDir(entry.Args)), ssh: entry.SSHConnection})
			}
		case probe:
		case entry.Method == "session/prompt" && len(out) > 0:
			var params struct {
				Prompt []struct{ Text string } `json:"prompt"`
			}
			_ = json.Unmarshal(entry.Params, &params)
			// The pool's usage read sends agy's /usage command too.
			if params.Prompt[0].Text != gemini.UsageCommand {
				out[len(out)-1].prompt = params.Prompt[0].Text
			}
		case entry.Method == "session/resume" && len(out) > 0:
			var params struct{ SessionID string }
			_ = json.Unmarshal(entry.Params, &params)
			out[len(out)-1].resumed = params.SessionID
		}
	}
	return out
}

func holdAll(t *testing.T, store agypool.Store, holds map[string]time.Duration) {
	t.Helper()
	now := time.Now().UTC()
	if err := store.Update(now, func(_ *agypool.Config, st *agypool.State) ([]agypool.Event, error) {
		for name, d := range holds {
			*st, _ = agypool.Observe(*st, name, "gemini-4-neon", gemini.Outcome{Kind: gemini.KindQuota, ResetsAt: now.Add(d), QuotaGroup: gemini.QuotaGroupGemini}, "", now)
		}
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestAPooledJobMovesOnWhenAnAccountIsSpent(t *testing.T) {
	for _, tc := range []struct {
		name         string
		spent        fakeagy.Script
		continuation bool
	}{
		{"before work: the same prompt", fakeagy.Script{SessionID: "sess-a", StopReason: "refusal", Reply: neonQuota}, false},
		{"after a tool call: a fresh conversation that continues", fakeagy.Script{SessionID: "sess-a", Updates: []map[string]any{
			fakeagy.Text("Reading."), fakeagy.Tool("Read file"),
		}, Stop: strings.TrimPrefix(neonQuota, "RESOURCE_EXHAUSTED (code 429): "), StopLog: neonQuota}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cwd, record, store := poolEnvironment(t, fakeagy.Script{ByAccount: map[string]fakeagy.Script{
				"a": tc.spent,
				"b": {SessionID: "sess-b", Reply: "Done on b."},
			}}, "a", "b", "c")
			res := geminiJob(t, cwd, poolTask)
			if res.Status != result.StatusSuccess || finalMessage(res) != "Done on b." || res.Metadata.Account != "b" || res.Metadata.AgentSession != "sess-b" {
				t.Fatalf("status=%s final=%q account=%q session=%q summary=%q", res.Status, finalMessage(res), res.Metadata.Account, res.Metadata.AgentSession, res.Summary)
			}
			if got := res.Metadata.Attempts; len(got) != 2 || got[0].Account != "a" || got[0].Outcome != "quota" || got[0].AgentSession != "sess-a" || got[1].Account != "b" || got[1].Outcome != "success" {
				t.Fatalf("attempts %+v", got)
			}
			seen := starts(t, record)
			if len(seen) != 2 || seen[0].account != "a" || seen[1].account != "b" {
				t.Fatalf("starts %+v", seen)
			}
			for _, s := range seen {
				if s.ssh != poolSSH {
					t.Fatalf("a pool start without SSH_CONNECTION: %+v", s)
				}
			}
			if !strings.Contains(seen[0].prompt, poolTask) || strings.Contains(seen[0].prompt, "earlier conversation") {
				t.Fatalf("first prompt %q", seen[0].prompt)
			}
			continued := strings.Contains(seen[1].prompt, "earlier conversation on another Antigravity account")
			if continued != tc.continuation || !strings.Contains(seen[1].prompt, poolTask) || !tc.continuation && seen[1].prompt != seen[0].prompt {
				t.Fatalf("second prompt (continuation %v): %q", tc.continuation, seen[1].prompt)
			}
			job, err := jobs.NewStore(cwd).Load(res.Metadata.JobID)
			if err != nil || job.Account != "b" {
				t.Fatalf("job account %q %v", job.Account, err)
			}
			_, st, err := store.Load()
			if err != nil || st.Active[gemini.QuotaGroupGemini] != "b" || !st.Accounts["a"].Groups[gemini.QuotaGroupGemini].HeldUntil.After(time.Now().Add(3*time.Hour)) {
				t.Fatalf("state %+v %v", st, err)
			}
		})
	}
}

// A pooled job's agy is asked for its usage as the attempt ends, on a
// session of its own: the pool keeps the reading, and the job's reply is its
// own.
func TestAPooledJobReadsItsAccountsUsage(t *testing.T) {
	resets := time.Now().Add(48 * time.Hour).UTC().Format("2006-01-02 15:04 UTC") // A reading past its reset counts no more.
	usage := "### Session\n- Context: 9 / 1048576 tokens (0%)\n\n### Quota\n- **Gemini Models**\n  - Weekly Limit Remaining: 64% (resets " + resets + ")\n  - Five Hour Limit Remaining: disabled\n- **Claude and GPT models**\n  - Weekly Limit Remaining: 100%\n"
	cwd, _, store := poolEnvironment(t, fakeagy.Script{SessionID: "sess-a", Reply: "Done on a.", Usage: usage}, "a")
	res := geminiJob(t, cwd, poolTask)
	if res.Status != result.StatusSuccess || finalMessage(res) != "Done on a." || res.Metadata.AgentSession != "sess-a" {
		t.Fatalf("status=%s final=%q session=%q", res.Status, finalMessage(res), res.Metadata.AgentSession)
	}
	_, st, err := store.Load()
	q := st.Accounts["a"].Groups[gemini.QuotaGroupGemini].Quota
	if err != nil || q == nil || q.Source != agypool.QuotaFromJob || len(q.Windows) != 1 || q.Windows[0].Fraction != 0.64 {
		t.Fatalf("reading %+v %v", q, err)
	}
	if o := st.Accounts["a"].Groups[gemini.QuotaGroupNonGoogle].Quota; o == nil || o.Windows[0].Fraction != 1 {
		t.Fatalf("claude/gpt reading %+v", o)
	}
}

func TestEverySpentAccountStopsTheJobWithTheFirstReturn(t *testing.T) {
	cwd, record, store := poolEnvironment(t, fakeagy.Script{Reply: "never"}, "a", "b")
	holdAll(t, store, map[string]time.Duration{"a": 2 * time.Hour, "b": time.Hour})
	res := geminiJob(t, cwd, "work")
	at := res.Metadata.UsageResetsAt
	if res.Status != result.StatusUsageLimited || res.Metadata.UsageScope != "pool" || at == nil || at.Sub(time.Now().Add(time.Hour)).Abs() > time.Minute {
		t.Fatalf("status=%s scope=%q resets=%v summary=%q", res.Status, res.Metadata.UsageScope, at, res.Summary)
	}
	if seen := starts(t, record); len(seen) != 0 {
		t.Fatalf("agy started: %+v", seen)
	}
	// Control: pinned to a spent account, the scope is that account but the deadline still belongs to the group.
	pinned := geminiJob(t, cwd, "--account", "a", "work")
	if pinned.Status != result.StatusUsageLimited || pinned.Metadata.UsageScope != "account" || pinned.Metadata.UsageResetsAt == nil || !pinned.Metadata.UsageResetsAt.Equal(*at) {
		t.Fatalf("pinned: status=%s scope=%q resets=%v", pinned.Status, pinned.Metadata.UsageScope, pinned.Metadata.UsageResetsAt)
	}
	var status agypool.Status
	out := poolCLI(t, cwd, "", "status", "--json")
	if err := json.Unmarshal(out, &status); err != nil || status.Groups[0].Spent != 2 || status.Groups[0].FirstBack.IsZero() {
		t.Fatalf("status %s %v", out, err)
	}
}

func TestAResumeGoesToItsSessionsAccountAndContinuesElsewhereWhenSpent(t *testing.T) {
	cwd, record, store := poolEnvironment(t, fakeagy.Script{ByAccount: map[string]fakeagy.Script{
		"a": {SessionID: "sess-a", Reply: "on a"},
		"b": {SessionID: "sess-b", Reply: "on b"},
	}}, "a", "b")
	first := geminiJob(t, cwd, "--account", "b", "start")
	if first.Metadata.Account != "b" || first.Metadata.AgentSession != "sess-b" {
		t.Fatalf("first %+v", first.Metadata)
	}
	resumed := geminiJob(t, cwd, "--resume", "sess-b", "go on")
	if resumed.Status != result.StatusSuccess || resumed.Metadata.Account != "b" {
		t.Fatalf("resumed on %q: %s %q", resumed.Metadata.Account, resumed.Status, resumed.Summary)
	}
	seen := starts(t, record)
	if last := seen[len(seen)-1]; last.account != "b" || last.resumed != "sess-b" {
		t.Fatalf("resume start %+v", last)
	}

	holdAll(t, store, map[string]time.Duration{"b": time.Hour})
	moved := geminiJob(t, cwd, "--resume", "sess-b", "go on")
	if moved.Status != result.StatusSuccess || moved.Metadata.Account != "a" || moved.Metadata.AgentSession != "sess-a" {
		t.Fatalf("moved: %s on %q session %q", moved.Status, moved.Metadata.Account, moved.Metadata.AgentSession)
	}
	seen = starts(t, record)
	last := seen[len(seen)-1]
	if last.account != "a" || last.resumed != "" || !strings.Contains(last.prompt, "go on") || !strings.Contains(last.prompt, "earlier conversation") {
		t.Fatalf("moved start %+v", last)
	}
}

func TestJobsStartedTogetherShareTheActiveAccount(t *testing.T) {
	cwd, _, store := poolEnvironment(t, fakeagy.Script{Reply: "done"}, "a", "b", "c")
	var wg sync.WaitGroup
	ids := make([]string, 3)
	for i := range ids {
		wg.Add(1)
		go func() {
			defer wg.Done()
			cmd := exec.Command(os.Args[0], "--async", "--agent", "gemini", "--model", "neon", "work")
			cmd.Dir = cwd
			out, err := cmd.Output()
			var res result.Result
			if err != nil || json.Unmarshal(out, &res) != nil {
				t.Errorf("launch: %v %s", err, out)
				return
			}
			ids[i] = res.Metadata.JobID
		}()
	}
	wg.Wait()
	for _, id := range ids {
		if id == "" {
			t.FailNow()
		}
		res := cliResult(t, cwd, "--wait", id)
		if res.Status != result.StatusSuccess || res.Metadata.Account != "a" {
			t.Fatalf("job %s: %s on %q", id, res.Status, res.Metadata.Account)
		}
	}
	events, err := store.Events()
	if err != nil {
		t.Fatal(err)
	}
	var moves int
	for _, event := range events {
		if event.Kind == agypool.EventActive {
			moves++
		}
	}
	if moves != 1 {
		t.Fatalf("the group moved %d times: %+v", moves, events)
	}
}

func TestOnlyPoolStartsCarrySSHConnection(t *testing.T) {
	cwd, record := fakeAgyEnvironment(t, fakeagy.Script{Reply: "done"})
	t.Setenv("SSH_CONNECTION", "")
	if res := geminiJob(t, cwd, "work"); res.Status != result.StatusSuccess || res.Metadata.Account != "" {
		t.Fatalf("no pool: %s on %q", res.Status, res.Metadata.Account)
	}
	seen := starts(t, record)
	if len(seen) != 1 || seen[0].ssh != "" || seen[0].account != "." {
		t.Fatalf("a start with no pool: %+v", seen)
	}
}

// poolCLI runs `peeragent agy-pool ...` with stdin and returns its output.
func poolCLI(t *testing.T, cwd, stdin string, args ...string) []byte {
	t.Helper()
	out, err := poolCommand(cwd, stdin, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("agy-pool %q: %v\n%s", args, err, out)
	}
	return out
}

func poolCommand(cwd, stdin string, args ...string) *exec.Cmd {
	cmd := exec.Command(os.Args[0], append([]string{"agy-pool"}, args...)...)
	cmd.Dir = cwd
	cmd.Stdin = strings.NewReader(stdin)
	return cmd
}

// newFolders are sign-in folders an add left behind unnamed.
func newFolders(t *testing.T, store agypool.Store) []string {
	t.Helper()
	matches, _ := filepath.Glob(filepath.Join(store.Root, "accounts", ".new-*"))
	return matches
}

func TestAddSignsAnAccountInWithTheCodeTypedAndTestsIt(t *testing.T) {
	cwd, record, store := poolEnvironment(t, fakeagy.Script{LoginCode: "4/right-code", RequireSignIn: true})
	t.Setenv("DISPLAY", ":0")
	out := poolCLI(t, cwd, "4/right-code\n", "add", "main", "--no-browser")
	if !strings.Contains(string(out), fakeagy.LoginLink) || !strings.Contains(string(out), "Added main: signed in and working") {
		t.Fatalf("output:\n%s", out)
	}
	cfg, st, err := store.Load()
	if err != nil || !cfg.Has("main") || !cfg.Accounts[0].Automatic || !st.Accounts["main"].NeedsSignIn.IsZero() {
		t.Fatalf("pool %+v state %+v %v", cfg, st, err)
	}
	if _, err := os.Stat(filepath.Join(store.AccountDir("main"), "antigravity-acp", "antigravity-oauth-token")); err != nil || len(newFolders(t, store)) != 0 {
		t.Fatalf("main's folder: %v; left behind %v", err, newFolders(t, store))
	}
	entries := fakeagy.Read(t, record)
	login := entries[0]
	if !strings.Contains(strings.Join(login.Args, " "), "--login") || login.SSHConnection != poolSSH || login.Display != "" ||
		!strings.HasPrefix(filepath.Base(fakeagy.GeminiDir(login.Args)), ".new-") {
		t.Fatalf("sign-in start %+v", login)
	}
	// The test reads usage with agy's /usage command, which spends nothing.
	if got := methods(entries); strings.Join(got, ",") != "initialize,session/new,session/prompt" {
		t.Fatalf("test sent %v", got)
	}
	if probe := entries[1]; probe.PID == 0 || probe.SSHConnection != poolSSH || fakeagy.GeminiDir(probe.Args) != fakeagy.GeminiDir(login.Args) {
		t.Fatalf("test start %+v", probe)
	}

	// Control: a wrong code adds nothing and leaves nothing behind.
	failed := poolCommand(cwd, "4/wrong\n", "add", "spare", "--no-browser")
	if out, err := failed.CombinedOutput(); err == nil || !strings.Contains(string(out), "nothing was added") {
		t.Fatalf("wrong code: %v\n%s", err, out)
	}
	if cfg, _, _ := store.Load(); len(cfg.Accounts) != 1 || len(newFolders(t, store)) != 0 {
		t.Fatalf("a failed add changed the pool: %+v, %v", cfg.Accounts, newFolders(t, store))
	}
	poolCLI(t, cwd, "4/right-code\n", "login", "main", "--no-browser")
	if _, st, _ := store.Load(); !st.Accounts["main"].NeedsSignIn.IsZero() {
		t.Fatalf("login left main waiting: %+v", st.Accounts["main"])
	}
	// A refused code offers a fresh link in the same run; a pasted copy's
	// surrounding spaces and the address Google landed on are both taken.
	out = poolCLI(t, cwd, "4/stale\n  https://antigravity.google/oauth-callback?code=4/right-code&state=s \r\n", "add", "second", "--no-browser")
	if !strings.Contains(string(out), "Google refused that code") || !strings.Contains(string(out), "fresh link (2 of 3)") ||
		strings.Count(string(out), fakeagy.LoginLink) != 2 || !strings.Contains(string(out), "Added second: signed in and working") {
		t.Fatalf("retry:\n%s", out)
	}
	// Three refusals end the run, and nothing is added.
	failed = poolCommand(cwd, "4/a\n4/b\n4/c\n4/right-code\n", "add", "third", "--no-browser")
	if out, err := failed.CombinedOutput(); err == nil || !strings.Contains(string(out), "Google refused that code") || strings.Count(string(out), fakeagy.LoginLink) != 3 {
		t.Fatalf("three refusals: %v\n%s", err, out)
	}
	if cfg, _, _ := store.Load(); cfg.Has("third") || len(newFolders(t, store)) != 0 {
		t.Fatalf("refused add changed the pool: %+v %v", cfg.Accounts, newFolders(t, store))
	}
	// No code is kept anywhere in the pool, and none shows but as typed.
	_ = filepath.WalkDir(store.Root, func(path string, entry os.DirEntry, err error) error {
		if err == nil && !entry.IsDir() {
			if data, _ := os.ReadFile(path); bytes.Contains(data, []byte("right-code")) || bytes.Contains(data, []byte("4/stale")) {
				t.Errorf("%s holds a code", path)
			}
		}
		return nil
	})
	if strings.Contains(string(out), "right-code") || strings.Contains(string(out), fakeagy.LoginSentinel) {
		t.Fatalf("output shows a code or credential:\n%s", out)
	}
}

func TestAddNamesTheAccountByItsEmail(t *testing.T) {
	cwd, _, store := poolEnvironment(t, fakeagy.Script{LoginEmail: "First.Last@example.com", Reply: "done"})
	out := poolCLI(t, cwd, "4/code\n", "add", "--no-browser")
	cfg, _, _ := store.Load()
	if !strings.Contains(string(out), "Added first.last") || len(cfg.Accounts) != 1 || cfg.Accounts[0].Name != "first.last" || cfg.Accounts[0].Email != "first.last@example.com" {
		t.Fatalf("pool %+v\n%s", cfg.Accounts, out)
	}
	if info, err := os.Stat(store.AccountDir("first.last")); err != nil || !info.IsDir() {
		t.Fatalf("folder: %v", err)
	}

	// The same Google account again changes nothing.
	out = poolCLI(t, cwd, "4/code\n", "add", "--no-browser")
	if cfg, _, _ := store.Load(); !strings.Contains(string(out), "already in the pool as first.last; nothing changed") || len(cfg.Accounts) != 1 || len(newFolders(t, store)) != 0 {
		t.Fatalf("second add: %+v %v\n%s", cfg.Accounts, newFolders(t, store), out)
	}

	// Another address with the same name before the @ is named in full.
	fakeagy.Use(t, cwd, fakeagy.Script{LoginEmail: "first.last@other.org", Reply: "done"})
	poolCLI(t, cwd, "4/code\n", "add", "--no-browser")
	// Control: a sign-in that names no account falls back to account1.
	fakeagy.Use(t, cwd, fakeagy.Script{Reply: "done"})
	out = poolCLI(t, cwd, "4/code\n", "add", "--no-browser")
	if !strings.Contains(string(out), "did not say which Google account") {
		t.Fatalf("no email:\n%s", out)
	}
	cfg, _, _ = store.Load()
	var names []string
	for _, account := range cfg.Accounts {
		names = append(names, account.Name)
	}
	if strings.Join(names, ",") != "first.last,first.last@other.org,account1" {
		t.Fatalf("names %v", names)
	}

	// A job names the account and never its email.
	cmd := exec.Command(os.Args[0], "--agent", "gemini", "--model", "neon", "--account", "first.last", "work")
	cmd.Dir = cwd
	raw, err := cmd.Output()
	if err != nil || !strings.Contains(string(raw), `"account":"first.last"`) || strings.Contains(string(raw), "example.com") {
		t.Fatalf("job result: %v\n%s", err, raw)
	}
}

func TestRemoveAsksForYesAndDeletesTheFolder(t *testing.T) {
	cwd, _, store := poolEnvironment(t, fakeagy.Script{}, "a")
	if out, err := poolCommand(cwd, "", "remove", "a").CombinedOutput(); err == nil || !strings.Contains(string(out), "--yes") {
		t.Fatalf("remove without --yes: %v\n%s", err, out)
	}
	if _, err := os.Stat(store.AccountDir("a")); err != nil {
		t.Fatalf("the folder went without --yes: %v", err)
	}
	poolCLI(t, cwd, "", "remove", "a", "--yes")
	if cfg, _, _ := store.Load(); cfg.Has("a") {
		t.Fatal("a is still in the pool")
	}
	if _, err := os.Stat(store.AccountDir("a")); !os.IsNotExist(err) {
		t.Fatalf("the folder is still there: %v", err)
	}
}

func TestInstallServiceWritesAUserUnitThatRunsThePage(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the user service is systemd's")
	}
	cwd, _, store := poolEnvironment(t, fakeagy.Script{})
	config := filepath.Join(cwd, "xdg")
	bin := filepath.Join(cwd, "bin")
	calls := filepath.Join(cwd, "systemctl-calls")
	if err := os.WriteFile(filepath.Join(bin, "systemctl"), []byte("#!/bin/sh\necho \"$@\" >> "+calls+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := poolCommand(cwd, "", "install-service", "--port", "4400")
	cmd.Env = append(os.Environ(), "XDG_CONFIG_HOME="+config)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	unit, err := os.ReadFile(filepath.Join(config, "systemd", "user", "peeragent-agy-pool.service"))
	if err != nil || !strings.Contains(string(unit), "agy-pool serve --port 4400 --no-browser") || !strings.Contains(string(unit), agypool.RootEnv+"="+store.Root) || !strings.Contains(string(unit), "WantedBy=default.target") {
		t.Fatalf("unit %v:\n%s", err, unit)
	}
	if got, _ := os.ReadFile(calls); !strings.Contains(string(got), "--user enable --now peeragent-agy-pool.service") {
		t.Fatalf("systemctl calls:\n%s", got)
	}
}
