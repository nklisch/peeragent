package heavy

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestMain(m *testing.M) {
	if os.Getenv("PEERAGENT_FAKE_HEAVY") == "1" {
		switch strings.Join(os.Args[1:], " ") {
		case "receive":
			fmt.Print(os.Getenv("HEAVY_PARENT_SESSIONS"))
			os.Exit(0)
		}
		os.Exit(2)
	}
	os.Exit(m.Run())
}

func fakeHeavy(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	name := "heavy"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	data, err := os.ReadFile(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, data, 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("PEERAGENT_FAKE_HEAVY", "1")
	return path
}

func TestLaunchLineageEnvironmentReceived(t *testing.T) {
	path := fakeHeavy(t)
	for _, tc := range []struct{ name, heavy, codex, inherited, want string }{
		{"heavy session", "fallback", "thread", "", "fallback"},
		{"codex thread", "", "thread", "ancestor", "ancestor:thread"},
		{"none", "", "", "ancestor", "ancestor"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HEAVY_SESSION", tc.heavy)
			t.Setenv("CODEX_THREAD_ID", tc.codex)
			t.Setenv("HEAVY_PARENT_SESSIONS", tc.inherited)
			t.Setenv("CLAUDE_CODE_SESSION_ID", "")
			t.Setenv("CLAUDE_SESSION_ID", "")
			cmd := exec.Command(path, "receive")
			cmd.Env = LaunchEnvironment(os.Environ())
			data, err := cmd.Output()
			if err != nil || string(data) != tc.want {
				t.Fatalf("received %q, %v; want %q", data, err, tc.want)
			}
		})
	}
}

// The current heavy client's --help names no subcommands, so the whoami probe
// fails and the lineage comes from the environment in the client's own order.
func TestLaunchLineageFromClaudeSession(t *testing.T) {
	path := fakeHeavy(t)
	for _, tc := range []struct{ name, heavy, codex, claudeCode, claude, inherited, want string }{
		{"claude code session", "", "", "launcher", "", "", "launcher"},
		{"claude session", "", "", "", "older", "", "older"},
		{"claude code before claude", "", "", "launcher", "older", "", "launcher"},
		{"codex thread before claude", "", "thread", "launcher", "", "", "thread"},
		{"heavy session first", "fallback", "thread", "launcher", "", "", "fallback"},
		{"extends lineage", "", "", "launcher", "", "root:middle", "root:middle:launcher"},
		{"control: no session", "", "", "", "", "", ""},
		{"control: lineage untouched", "", "", "", "", "root", "root"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HEAVY_SESSION", tc.heavy)
			t.Setenv("CODEX_THREAD_ID", tc.codex)
			t.Setenv("CLAUDE_CODE_SESSION_ID", tc.claudeCode)
			t.Setenv("CLAUDE_SESSION_ID", tc.claude)
			t.Setenv("HEAVY_PARENT_SESSIONS", tc.inherited)
			env := LaunchEnvironment(os.Environ())
			cmd := exec.Command(path, "receive")
			cmd.Env = env
			data, err := cmd.Output()
			if err != nil || string(data) != tc.want {
				t.Fatalf("received %q, %v; want %q", data, err, tc.want)
			}
			// The target keeps its own identity: lineage adds, never replaces.
			for key, value := range map[string]string{"CODEX_THREAD_ID": tc.codex, "CLAUDE_CODE_SESSION_ID": tc.claudeCode, "HEAVY_SESSION": tc.heavy} {
				found := false
				for _, entry := range env {
					found = found || entry == key+"="+value
				}
				if !found {
					t.Fatalf("%s=%q not kept in %v", key, value, env)
				}
			}
		})
	}
}

func TestMissingHeavyLineageFallback(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	t.Setenv("HEAVY_SESSION", "session")
	env := LaunchEnvironment([]string{"HEAVY_SESSION=session", "OTHER=kept"})
	if !reflect.DeepEqual(env, []string{"HEAVY_SESSION=session", "OTHER=kept", "HEAVY_PARENT_SESSIONS=session"}) {
		t.Fatal(env)
	}
	if got := LaunchEnvironment([]string{"OTHER=kept"}); !reflect.DeepEqual(got, []string{"OTHER=kept"}) {
		t.Fatal(got)
	}
}

func serve(t *testing.T, answer http.HandlerFunc) {
	t.Helper()
	server := httptest.NewServer(answer)
	t.Cleanup(server.Close)
	t.Setenv("HEAVYD_DASHBOARD", server.URL)
}

func TestPendingAncestryOwnersAndStates(t *testing.T) {
	serve(t, func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, `{"queued":[
 {"id":"descendant","pid":%d,"state":"queued","argv":["go","test","./..."]},
 {"id":"direct-owner","state":"placing","owner":"target","command":"go build"}],
 "running":[
 {"id":"owned","state":"running","owners":["ancestor","target"],"command":"cargo build"},
 {"id":"collecting","state":"collecting","owner":"target","command":"capture"},
 {"id":"finished","state":"succeeded","owner":"target"},
 {"id":"other","state":"running","owner":"someone-else"}]}`, os.Getpid())
	})
	got, known := Pending(os.Getppid(), "target", 10*time.Second)
	want := []Step{{"descendant", "queued", "go test ./..."}, {"direct-owner", "placing", "go build"}, {"owned", "running", "cargo build"}, {"collecting", "collecting", "capture"}}
	if !known || !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v (known %v), want %#v", got, known, want)
	}
}

// No answer from an installed heavy is not an empty list.
func TestPendingTellsNoneFromNoAnswer(t *testing.T) {
	for _, tc := range []struct {
		name      string
		installed bool
		answer    http.HandlerFunc
		known     bool
	}{
		{"nothing live", true, func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, `{"queued":[],"running":[]}`) }, true},
		{"slow", true, func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }, false},
		{"failing", true, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(500) }, false},
		{"no heavy here", false, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(500) }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.installed {
				fakeHeavy(t)
			} else {
				t.Setenv("PATH", t.TempDir())
			}
			serve(t, tc.answer)
			if got, known := Pending(0, "session", 300*time.Millisecond); len(got) != 0 || known != tc.known {
				t.Fatalf("%v known %v, want %v", got, known, tc.known)
			}
		})
	}
}

func TestDescendedRejectsUnrelatedAndHandlesOrphans(t *testing.T) {
	processes := map[int]process{10: {parent: 2, session: 10}, 20: {parent: 10, session: 10}, 30: {parent: 1, session: 10}, 40: {parent: 1, session: 40}, 50: {parent: 51}, 51: {parent: 50}}
	for _, tc := range []struct {
		pid, root int
		want      bool
	}{{20, 10, true}, {30, 10, true}, {40, 10, false}, {50, 10, false}, {0, 10, false}, {20, 0, false}} {
		if got := descended(tc.pid, tc.root, processes); got != tc.want {
			t.Fatalf("descended(%d,%d)=%v", tc.pid, tc.root, got)
		}
	}
}

func TestDecodeOverview(t *testing.T) {
	for _, input := range []string{`[{"id":"a"}]`, `{"jobs":[{"id":"a"}]}`, `{"queued":[{"id":"a"}],"running":[]}`} {
		list, ok := decode([]byte(input))
		if !ok || len(list) != 1 || list[0].ID != "a" {
			t.Fatal(input, list, ok)
		}
	}
}
