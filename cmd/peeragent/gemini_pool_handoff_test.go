package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/nklisch/peeragent/internal/agypool"
	"github.com/nklisch/peeragent/internal/gemini"
	"github.com/nklisch/peeragent/internal/jobs"
	"github.com/nklisch/peeragent/internal/result"
	"github.com/nklisch/peeragent/internal/testsupport/fakeagy"
)

const quotaStop = "Individual quota reached. Please upgrade your subscription to increase your limits. Resets in 4h0m0s."

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.invalid"}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func clearHolds(t *testing.T, store agypool.Store, names ...string) {
	t.Helper()
	if err := store.Update(time.Now(), func(_ *agypool.Config, st *agypool.State) ([]agypool.Event, error) {
		for _, name := range names {
			account := st.Accounts[name]
			account.Groups, account.NeedsSignIn, account.NeedsVerification, account.CooldownUntil = nil, time.Time{}, nil, time.Time{}
			st.Accounts[name] = account
		}
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}
}

// A conversation continuing work on the next account is told where the work
// began, what to check before repeating anything, and what the earlier one
// last said, ahead of the task.
func TestAHandOffCarriesWhereTheWorkBegan(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake agent commits through sh")
	}
	cwd, record, _ := poolEnvironment(t, fakeagy.Script{ByAccount: map[string]fakeagy.Script{
		"a": {SessionID: "sess-hand-a", Shell: "echo done > done.txt && git add done.txt && git -c user.name=t -c user.email=t@example.invalid commit -qm done",
			Updates: []map[string]any{fakeagy.Tool("Write done.txt"), fakeagy.Text("Committed done.txt; the tests are next.")}, Stop: quotaStop},
		"b": {SessionID: "sess-hand-b", Reply: "Done on b."},
	}}, "a", "b")
	git(t, cwd, "init", "-q")
	if err := os.WriteFile(filepath.Join(cwd, "README"), []byte("start\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, cwd, "add", "README")
	git(t, cwd, "commit", "-qm", "start")
	start := git(t, cwd, "rev-parse", "HEAD")

	res := geminiJob(t, cwd, poolTask)
	if res.Status != result.StatusSuccess || res.Metadata.Account != "b" {
		t.Fatalf("status=%s account=%q summary=%q", res.Status, res.Metadata.Account, res.Summary)
	}
	if git(t, cwd, "rev-parse", "HEAD") == start {
		t.Fatal("the first account's commit is missing: the case proves nothing")
	}
	seen := starts(t, record)
	prompt := seen[len(seen)-1].prompt
	for _, want := range []string{
		"git log --oneline " + start + "..HEAD", "git diff --staged", "outside this working tree", "Do not redo",
		"peeragent messages " + res.Metadata.JobID, "Committed done.txt; the tests are next.", poolTask,
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("the next account's prompt lacks %q:\n%s", want, prompt)
		}
	}
	if strings.Index(prompt, "Before you change anything") > strings.Index(prompt, poolTask) {
		t.Fatalf("the checks follow the task:\n%s", prompt)
	}
}

// A resumed session whose first task is gone is never continued blind on
// another account: it waits for its own, and goes back to it, never to agy's
// own sign-in, though its worktree was removed.
func TestAResumeWithoutItsTaskWaitsForItsOwnAccount(t *testing.T) {
	root, record, store := poolEnvironment(t, fakeagy.Script{ByAccount: map[string]fakeagy.Script{
		"a": {SessionID: "sess-held-a", Reply: "on a"},
		"b": {SessionID: "sess-held-b", Reply: "on b"},
	}}, "a", "b")
	first, replacement := filepath.Join(root, "first"), filepath.Join(root, "replacement")
	for _, dir := range []string{first, replacement} {
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	opened := cliResult(t, first, "--agent", "gemini", "--model", "neon", "--account", "b", "the original task")
	if opened.Metadata.AgentSession != "sess-held-b" || opened.Metadata.SessionAccount != "b" {
		t.Fatalf("opened %+v", opened.Metadata)
	}
	firstJob, err := jobs.NewStore(first).Load(opened.Metadata.JobID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(first); err != nil {
		t.Fatal(err)
	}
	// A job launched before records left the folder took its task with the folder.
	if err := os.RemoveAll(filepath.Dir(firstJob.LogPath)); err != nil {
		t.Fatal(err)
	}
	holdAll(t, store, map[string]time.Duration{"b": time.Hour})
	before := len(starts(t, record))
	held := geminiJob(t, replacement, "--resume", "sess-held-b", "--cwd", replacement, "continue")
	if held.Status != result.StatusUsageLimited || held.Metadata.UsageScope != "account" || !strings.Contains(held.Summary, "does not have the task it began with") {
		t.Fatalf("held: status=%s scope=%q summary=%q", held.Status, held.Metadata.UsageScope, held.Summary)
	}
	if len(starts(t, record)) != before {
		t.Fatal("agy started for a resume that had to wait")
	}

	clearHolds(t, store, "b")
	resumed := geminiJob(t, replacement, "--resume", "sess-held-b", "--cwd", replacement, "continue")
	seen := starts(t, record)
	if last := seen[len(seen)-1]; resumed.Status != result.StatusSuccess || last.account != "b" || last.resumed != "sess-held-b" {
		t.Fatalf("resumed: %s; start %+v", resumed.Status, last)
	}
}

// A session belongs to the account it was opened on: a later account that
// never opened it, and a refused resume, change nothing.
func TestASessionStaysWithTheAccountItWasOpenedOn(t *testing.T) {
	cwd, record, store := poolEnvironment(t, fakeagy.Script{ByAccount: map[string]fakeagy.Script{
		"a": {SessionID: "sess-own-a", Updates: []map[string]any{fakeagy.Tool("Edit"), fakeagy.Text("Half done.")}, Stop: quotaStop},
		"b": {NewError: &fakeagy.RPCError{Code: -32000, Message: "Authentication required"}},
	}}, "a", "b")
	// b was probed for its quota a moment ago, so the job's own attempt is
	// what meets its lapsed sign-in.
	if err := store.Update(time.Now(), func(_ *agypool.Config, st *agypool.State) ([]agypool.Event, error) {
		if st.Accounts == nil {
			st.Accounts = map[string]agypool.AccountState{}
		}
		st.Accounts["b"] = agypool.AccountState{QuotaProbedAt: time.Now().UTC()}
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}
	res := geminiJob(t, cwd, "work")
	if res.Metadata.AgentSession != "sess-own-a" || res.Metadata.SessionAccount != "a" || res.Metadata.Account != "b" {
		t.Fatalf("session %q on %q, last account %q", res.Metadata.AgentSession, res.Metadata.SessionAccount, res.Metadata.Account)
	}
	if job, err := jobs.NewStore(cwd).Load(res.Metadata.JobID); err != nil || job.SessionAccount != "a" {
		t.Fatalf("job session account %q %v", job.SessionAccount, err)
	}
	// Refused while a is held and b signed out: still a's session.
	refused := geminiJob(t, cwd, "--resume", "sess-own-a", "go on")
	if refused.Status == result.StatusSuccess || refused.Metadata.SessionAccount != "a" {
		t.Fatalf("refused: %s on %q", refused.Status, refused.Metadata.SessionAccount)
	}

	clearHolds(t, store, "a")
	fakeagy.Use(t, cwd, fakeagy.Script{ByAccount: map[string]fakeagy.Script{"a": {SessionID: "sess-own-a", Reply: "resumed on a"}}})
	resumed := geminiJob(t, cwd, "--resume", "sess-own-a", "go on")
	seen := starts(t, record)
	if last := seen[len(seen)-1]; resumed.Status != result.StatusSuccess || last.account != "a" || last.resumed != "sess-own-a" {
		t.Fatalf("resumed: %s %q; start %+v", resumed.Status, resumed.Summary, last)
	}
}

// An API key in the environment would win over the account's sign-in.
func TestPoolStartsDropCredentialsThatBypassTheAccount(t *testing.T) {
	cwd, record, _ := poolEnvironment(t, fakeagy.Script{Reply: "done"}, "a")
	t.Setenv("GEMINI_API_KEY", "a-key-that-would-win")
	if res := geminiJob(t, cwd, "work"); res.Status != result.StatusSuccess {
		t.Fatalf("status=%s", res.Status)
	}
	for _, entry := range fakeagy.Read(t, record) {
		if entry.PID != 0 && (entry.APIKey != "" || entry.AutoUpdateOff != "true") {
			t.Fatalf("a pool start kept the key or updates: %+v", entry)
		}
	}
}

// The sign-in shows Google's link and peeragent's words, never agy's own:
// the code it echoes and the credential it prints stay out of every output
// and file.
func TestSignInShowsOnlyTheLink(t *testing.T) {
	cwd, _, store := poolEnvironment(t, fakeagy.Script{LoginCode: "4/right-code", Reply: "done"})
	out := poolCLI(t, cwd, "4/right-code\n", "add", "main", "--no-browser")
	if !strings.Contains(string(out), fakeagy.LoginLink) || !strings.Contains(string(out), "Added main") {
		t.Fatalf("output:\n%s", out)
	}
	failed, _ := poolCommand(cwd, "4/wrong\n", "add", "spare", "--no-browser").CombinedOutput()
	if !strings.Contains(string(failed), "Google refused that code") {
		t.Fatalf("wrong code:\n%s", failed)
	}
	shown := string(out) + string(failed)
	for _, name := range []string{"pool.json", "state.json", "pool.sqlite"} {
		data, _ := os.ReadFile(filepath.Join(store.Root, name))
		shown += string(data)
	}
	for _, secret := range []string{"4/right-code", "4/wrong", fakeagy.LoginSentinel} {
		if strings.Contains(shown, secret) {
			t.Fatalf("%q was shown or kept:\n%s", secret, shown)
		}
	}
}

// A stop the pool decides keeps the pool's own words, in the result and in
// status.
func TestPoolStopsKeepTheirOwnWords(t *testing.T) {
	cwd, _, store := poolEnvironment(t, fakeagy.Script{Reply: "never"}, "a", "b")
	now := time.Now().UTC()
	if err := store.Update(now, func(_ *agypool.Config, st *agypool.State) ([]agypool.Event, error) {
		for _, name := range []string{"a", "b"} {
			*st, _ = agypool.Observe(*st, name, "gemini-4-neon", gemini.Outcome{Kind: gemini.KindBusy, Message: "overloaded", RetryDelay: 20 * time.Minute}, "", now)
		}
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}
	res := geminiJob(t, cwd, "work")
	status := cliResult(t, cwd, "--status", res.Metadata.JobID)
	for _, summary := range []string{res.Summary, status.Summary} {
		if !strings.Contains(summary, "turning away a, b") || strings.Contains(summary, "--retry-capacity") || strings.Contains(summary, "Codex") {
			t.Fatalf("result %s %q; status %q", res.Status, res.Summary, status.Summary)
		}
	}
}
