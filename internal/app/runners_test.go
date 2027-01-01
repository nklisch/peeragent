package app

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/nklisch/peeragent/internal/jobs"
)

func TestRefusedHeavySetLosesOnlyRefusedMembers(t *testing.T) {
	dir := fakeHeavy(t)
	for _, marker := range []string{"not_found-2", "wait_refused-3"} {
		if err := os.WriteFile(filepath.Join(dir, marker), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	members := []jobs.WaitMember{
		{Kind: RunnerHeavy, Handle: "1", Required: true},
		{Kind: RunnerHeavy, Handle: "2", Required: true},
		{Kind: RunnerHeavy, Handle: "3", Required: true},
	}
	// Default WaitAll wakes immediately on lost handles while #1 is still open.
	ends := strings.Join(WaitMembers(ctx, dir, jobs.WaitSet{Mode: jobs.WaitAll, Members: members}), "\n")
	for _, want := range []string{"#1 still going: queued", "#2 lost: not_found", "#3 lost: wait_refused"} {
		if !strings.Contains(ends, want) {
			t.Fatalf("WaitAll missing %q in %q", want, ends)
		}
	}
	// WaitEvery (--all) waits for #1 to finish too.
	every := strings.Join(WaitMembers(ctx, dir, jobs.WaitSet{Mode: jobs.WaitEvery, Members: members}), "\n")
	for _, want := range []string{"#1 ended: succeeded", "#2 lost: not_found", "#3 lost: wait_refused"} {
		if !strings.Contains(every, want) {
			t.Fatalf("WaitEvery missing %q in %q", want, every)
		}
	}
}

func TestHeavyOutageIsNeverAMemberEnd(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		back := time.Now().Add(2 * time.Minute)
		var notices []string
		w := heavyWaiter{
			run: func(context.Context, string, string, ...string) (int, string, string) {
				if time.Now().Before(back) {
					return 125, `{"type":"error","contract":{"kind":"Refused","cause":{"source":"heavy","code":"command","facts":{"message":"scheduler unreachable"}}}}`, ""
				}
				return 0, `{"handles":[{"handle":"3","state":"succeeded","exit":0}]}`, ""
			},
			say: func(line string) { notices = append(notices, line) },
		}
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
		defer cancel()
		ends := w.waitMembers(ctx, jobs.WaitSet{Mode: jobs.WaitAll, Members: []jobs.WaitMember{{Kind: RunnerHeavy, Handle: "3", Required: true}}})
		if time.Now().Before(back) || len(ends) != 1 || !strings.Contains(ends[0], "#3 ended: succeeded") {
			t.Fatalf("wanted only the final result after recovery, got %q", ends)
		}
		if len(notices) != 1 || !strings.Contains(notices[0], "scheduler unreachable") {
			t.Fatalf("wanted one outage notice, got %q", notices)
		}
	})
}

// Install the test binary as heavy so the follower exercises the same
// subprocess and JSON boundary on every platform.
func fakeHeavy(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	name := "heavy"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	bin, err := os.ReadFile(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), bin, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("HEAVYD_DASHBOARD", "http://127.0.0.1:1/api/overview")
	return dir
}

// Short checks report queued jobs unless ended-N exists. A follower sees
// the first job finish, or all jobs with --all; one with held-N only once ended-N exists.
func fakeHeavyMain() int {
	if len(os.Args) < 2 || os.Args[1] != "wait" {
		return 2
	}
	flags := flag.NewFlagSet("wait", flag.ContinueOnError)
	all := flags.Bool("all", false, "")
	longest := flags.Duration("longest", 0, "")
	flags.Bool("json", false, "")
	if err := flags.Parse(os.Args[2:]); err != nil {
		return 2
	}
	path, err := os.Executable()
	if err != nil {
		return 1
	}
	dir := filepath.Dir(path)
	marked := func(name string) bool {
		_, err := os.Stat(filepath.Join(dir, name))
		return err == nil
	}
	if os.Remove(filepath.Join(dir, "unreachable")) == nil {
		fmt.Fprintln(os.Stderr, "heavy unavailable")
		return 125
	}
	if marked("cancelled") {
		fmt.Println(`{"exit":0,"handles":[{"handle":"123","job":123,"state":"cancelled","verdict":"ended","exit":143}]}`)
		return 0
	}
	var answers []heavyAnswer
	code := 0
	for i, h := range flags.Args() {
		for _, cause := range []string{"not_found", "wait_refused"} {
			if marked(cause + "-" + h) {
				fmt.Printf(`{"type":"error","contract":{"kind":"Refused","cause":{"source":"heavy","code":%q}}}`, cause)
				return 125
			}
		}
		n, err := strconv.Atoi(h)
		if err != nil {
			return 2
		}
		state := "queued"
		verdict := "going"
		var exitCode *int
		var detail string
		var tail []string
		switch {
		case marked("lost-" + h):
			state, verdict, detail = "cancelled", "lost", "client gone"
		case marked("cancelled-" + h):
			c := 143
			state, verdict, exitCode = "cancelled", "ended", &c
			if raw, err := os.ReadFile(filepath.Join(dir, "cancelled-"+h)); err == nil && strings.TrimSpace(string(raw)) != "" {
				detail = strings.TrimSpace(string(raw))
			}
		case marked("failed-" + h):
			c := 1
			state, verdict = "failed", "ended"
			if raw, err := os.ReadFile(filepath.Join(dir, "failed-"+h)); err == nil {
				lines := strings.Split(strings.TrimRight(string(raw), "\n"), "\n")
				if len(lines) > 0 && lines[0] != "" {
					if parsed, err := strconv.Atoi(strings.TrimSpace(lines[0])); err == nil {
						c = parsed
						lines = lines[1:]
					}
				}
				for _, line := range lines {
					if line != "" {
						tail = append(tail, line)
					}
				}
			}
			exitCode = &c
		case marked("ended-"+h) || !marked("held-"+h) && *longest > time.Second && (*all || i == 0):
			c := 0
			state, verdict, exitCode = "succeeded", "ended", &c
		case *longest == time.Second:
			code = 82
		}
		answer := heavyAnswer{Handle: h, Job: &n, JobID: "id" + h, State: state, Verdict: verdict, Exit: exitCode, Detail: detail, Tail: tail}
		if rawScope, err := os.ReadFile(filepath.Join(dir, "client-scope-"+h)); err == nil {
			answer.ClientScope = strings.TrimSpace(string(rawScope))
		}
		answers = append(answers, answer)
	}
	if err := json.NewEncoder(os.Stdout).Encode(map[string]any{"handles": answers}); err != nil {
		return 1
	}
	return code
}

func TestParkRefusesMemberInOwnScopeAndAllowsOthers(t *testing.T) {
	dir := fakeHeavy(t)
	t.Setenv("PEERAGENT_STATE_DIR", t.TempDir())
	cwd := t.TempDir()
	store := jobs.NewStore(cwd)
	job, err := store.Create(cwd, jobs.ExecSpec{Agent: "codex", Model: "astra"}, "work")
	if err != nil {
		t.Fatal(err)
	}
	service := NewService(Options{})
	origScope := currentScopeUnit
	currentScopeUnit = func() string { return "peeragent-" + job.ID + "-1.scope" }
	t.Cleanup(func() { currentScopeUnit = origScope })

	// Same scope (with slice prefix) is refused.
	if err := os.WriteFile(filepath.Join(dir, "client-scope-10"), []byte("peeragent.slice/peeragent-"+job.ID+"-1.scope\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = service.Park(t.Context(), ParkRequest{Store: store, JobID: job.ID, Handles: []string{"10"}})
	if err == nil || !strings.Contains(err.Error(), "heavy --detach") || !strings.Contains(err.Error(), "directly") {
		t.Fatalf("expected refusal naming heavy --detach and direct runs, got %v", err)
	}

	// Same scope (bare unit name, as heavy H1 emits) is refused even when park's
	// own cgroup path has a non-unit child subcgroup under that scope.
	currentScopeUnit = func() string {
		return "/user.slice/user-1000.slice/user@1000.service/peeragent.slice/peeragent-" + job.ID + "-1.scope/sub"
	}
	if err := os.WriteFile(filepath.Join(dir, "client-scope-11"), []byte("peeragent-"+job.ID+"-1.scope\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Park(t.Context(), ParkRequest{Store: store, JobID: job.ID, Handles: []string{"11"}}); err == nil {
		t.Fatal("expected refusal for bare matching unit name under nested subcgroup")
	}

	// A member moved to heavyclients.slice parks cleanly.
	if err := os.WriteFile(filepath.Join(dir, "client-scope-12"), []byte("heavy-client-12.scope\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// A member reporting no client_scope (empty or JSON null) parks cleanly.
	receipt, err := service.Park(t.Context(), ParkRequest{Store: store, JobID: job.ID, Handles: []string{"12", "13"}})
	if err != nil || len(receipt.Members) != 2 {
		t.Fatalf("control park failed: receipt=%+v err=%v", receipt, err)
	}

	// Verify explicit JSON null client_scope unmarshals cleanly to empty string.
	var parsed heavyWaitResult
	if err := json.Unmarshal([]byte(`{"handles":[{"handle":"14","job":14,"state":"succeeded","client_scope":null}]}`), &parsed); err != nil {
		t.Fatalf("unmarshal null client_scope: %v", err)
	}
	if len(parsed.Handles) != 1 || parsed.Handles[0].ClientScope != "" {
		t.Fatalf("unexpected parsed null client_scope: %+v", parsed.Handles)
	}
}

func TestParkWakesOnPassedPartAndExplainsIt(t *testing.T) {
	w := heavyWaiter{run: func(ctx context.Context, dir, name string, args ...string) (int, string, string) {
		if strings.Join(args, " ") == "why 17" {
			return 0, "waiting for a card", ""
		}
		if args[0] != "wait" || !strings.Contains(strings.Join(args, " "), " 1 2") {
			t.Fatalf("unexpected call %v", args)
		}
		return 83, `{"handles":[{"handle":"1","state":"running","verdict":"stalled","outpaced":17},{"handle":"2","state":"queued","verdict":"going"}]}`, ""
	}}
	got := w.waitMembersWithOutcome(t.Context(), jobs.WaitSet{Mode: jobs.WaitAll, Members: []jobs.WaitMember{{Kind: RunnerHeavy, Handle: "1", Required: true}, {Kind: RunnerHeavy, Handle: "2", Required: true}}})
	if got.Failed || len(got.Open) != 2 || !strings.Contains(strings.Join(got.Lines, " "), "waiting for a card") {
		t.Fatalf("wake: %+v", got)
	}
}

func TestSharedFollowerPassesOnQueueWarning(t *testing.T) {
	dir := t.TempDir()
	hub := newHeavyHub(nil, nil)
	hub.learn(heavyAnswer{Handle: "1", Outpaced: 17, Verdict: "stalled", State: "running"})
	set := jobs.WaitSet{Mode: jobs.WaitAll, Members: []jobs.WaitMember{{Kind: RunnerHeavy, Handle: "1", Required: true}, {Kind: RunnerHeavy, Handle: "2", Required: true}}}
	job := jobs.Job{LogPath: filepath.Join(dir, "log")}
	shared := heavyWaiter{hub: hub}
	shared.followParked(t.Context(), job, set)
	calls := 0
	own := heavyWaiter{run: func(ctx context.Context, dir, name string, args ...string) (int, string, string) {
		if args[0] == "why" {
			return 0, "card occupied", ""
		}
		calls++
		if calls > 1 {
			t.Fatal("missed the warning")
		}
		return 82, `{"handles":[{"handle":"1","state":"running","verdict":"going"},{"handle":"2","state":"queued","verdict":"going"}]}`, ""
	}}
	got := own.followParked(t.Context(), job, set)
	if !got.Outpaced || !strings.Contains(strings.Join(got.Lines, " "), "card occupied") {
		t.Fatalf("wake: %+v", got)
	}
}
