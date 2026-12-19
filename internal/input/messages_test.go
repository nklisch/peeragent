package input

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nklisch/peeragent/internal/jobs"
)

func TestMessagingCommandsUseIndexAndExplicitDirectory(t *testing.T) {
	root := t.TempDir()
	t.Setenv("PEERAGENT_STATE_DIR", filepath.Join(root, "index"))
	id := "20261022T000000Z-12345678"
	if err := jobs.IndexJob(id, root); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"tell", id, "answer"}, {"tell", id, "--cwd", root, "answer"}, {"tell", id, "answer", "--cwd", root}} {
		req, err := Parse(args, nil, func() (string, error) { t.Fatal("index should resolve"); return "", nil })
		if err != nil || req.MessageCommand != "tell" || req.TaskText != "answer" || req.CWD != root {
			t.Fatalf("%v: %#v %v", args, req, err)
		}
	}
	for _, args := range [][]string{{"say", "--", "--literal"}, {"inbox"}, {"say", ""}} {
		req, err := Parse(args, nil, nil)
		if err != nil || req.MessageCommand != args[0] {
			t.Fatalf("%v %#v %v", args, req, err)
		}
	}
	for _, args := range [][]string{{"tell"}, {"tell", "bad", "answer"}, {"tell", id}, {"tell", id, "--cwd"}, {"inbox", "extra"}, {"say", "--bogus"}} {
		if _, err := Parse(args, nil, nil); err == nil {
			t.Fatalf("accepted %v", args)
		}
	}
	req, err := Parse([]string{"--agent", "codex", "--model", "terra", "--no-preamble", "task"}, nil, func() (string, error) { return root, nil })
	if err != nil || !req.NoPreamble {
		t.Fatalf("no-preamble %#v %v", req, err)
	}
}

func TestMessagingPromptFileMatchesLaunchJoining(t *testing.T) {
	root := t.TempDir()
	file := writeTempPrompt(t, " \nfrom file\nwith another line\n ")
	const id = "20261022T000000Z-12345678"
	for _, command := range []string{"tell", "say"} {
		for _, prefix := range [][]string{nil, {"  positional", "text  "}} {
			args := []string{command}
			if command == "tell" {
				args = append(args, id, "--cwd", root)
			}
			args = append(args, prefix...)
			args = append(args, "--prompt-file", file)
			got, err := Parse(args, nil, nil)
			launch, launchErr := Parse(append(append([]string{"--agent", "codex", "--model", "terra"}, prefix...), "--prompt-file", file), nil, fixedCWD)
			if err != nil || launchErr != nil || got.TaskText != launch.TaskText {
				t.Fatalf("%v: got %q (%v), launch %q (%v)", args, got.TaskText, err, launch.TaskText, launchErr)
			}
		}
	}
	for _, args := range [][]string{
		{"say", "--prompt-file"}, {"say", "--prompt-file", ""}, {"tell", id, "--prompt-file", "--cwd"},
		{"inbox", "--prompt-file", file}, {"say", "--prompt-file", filepath.Join(root, "missing")},
	} {
		if _, err := Parse(args, nil, nil); err == nil {
			t.Fatalf("accepted %v", args)
		}
	}
	if _, err := Parse([]string{"say", "--prompt-file", root}, nil, nil); err == nil || !strings.Contains(err.Error(), "read prompt file:") {
		t.Fatalf("directory read: %v", err)
	}
	if err := os.WriteFile(file, []byte(" \n\t"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Parse([]string{"tell", id, "--cwd", root, "--prompt-file", file}, nil, nil); err == nil {
		t.Fatal("tell accepted an empty message file")
	}
	got, err := Parse([]string{"say", "--", "--prompt-file", file}, nil, nil)
	if err != nil || got.TaskText != "--prompt-file "+file {
		t.Fatalf("literal flag: %#v %v", got, err)
	}
}

func TestSessionsAndNamedMessagingParsing(t *testing.T) {
	root := t.TempDir()
	file := writeTempPrompt(t, "from file")
	const id = "20261022T000000Z-12345678"

	// sessions subcommand
	for _, tc := range []struct {
		args []string
		json bool
		help bool
	}{
		{[]string{"sessions"}, false, false},
		{[]string{"sessions", "--text"}, false, false},
		{[]string{"sessions", "--json"}, true, false},
		{[]string{"sessions", "--help"}, false, true},
	} {
		req, err := Parse(tc.args, nil, nil)
		if err != nil || !req.Sessions || req.JSON != tc.json || req.Help != tc.help {
			t.Fatalf("%v: %#v %v", tc.args, req, err)
		}
	}
	for _, bad := range [][]string{{"sessions", "extra"}, {"sessions", "--bogus"}} {
		if _, err := Parse(bad, nil, nil); err == nil {
			t.Fatalf("accepted %v", bad)
		}
	}

	// say --to and --as
	req, err := Parse([]string{"say", "--to", "Native Rust client engine port", "--as", "codex-1", "hello", "--prompt-file", file}, nil, nil)
	if err != nil || req.MessageCommand != "say" || req.MessageTo != "Native Rust client engine port" || req.MessageAs != "codex-1" || req.TaskText != "hello\n\nfrom file" {
		t.Fatalf("say --to --as: %#v %v", req, err)
	}
	req, err = Parse([]string{"say", "--to", "orch-a", "peer question"}, nil, nil)
	if err != nil || req.MessageTo != "orch-a" || req.MessageAs != "" || req.TaskText != "peer question" {
		t.Fatalf("say --to: %#v %v", req, err)
	}
	for _, bad := range [][]string{
		{"say", "--as", "codex-1", "missing target"},
		{"say", "--to"},
		{"say", "--to", ""},
		{"say", "--to", "orch", "--as"},
		{"say", "--to", "orch", "--as", "../escape", "hi"},
		{"say", "--to", "orch", "--as", "has space", "hi"},
	} {
		if _, err := Parse(bad, nil, nil); err == nil {
			t.Fatalf("accepted %v", bad)
		}
	}

	// tell --as, inbox --as, messages --as
	req, err = Parse([]string{"tell", "--as", "codex-1", "answer", "--prompt-file", file}, nil, nil)
	if err != nil || req.MessageCommand != "tell" || req.MessageAs != "codex-1" || req.MessageJobID != "" || req.TaskText != "answer\n\nfrom file" {
		t.Fatalf("tell --as: %#v %v", req, err)
	}
	req, err = Parse([]string{"tell", "--as", "codex-1", "--", "--literal"}, nil, nil)
	if err != nil || req.MessageAs != "codex-1" || req.TaskText != "--literal" {
		t.Fatalf("tell --as --: %#v %v", req, err)
	}
	req, err = Parse([]string{"inbox", "--as", "codex-1"}, nil, nil)
	if err != nil || req.MessageCommand != "inbox" || req.MessageAs != "codex-1" {
		t.Fatalf("inbox --as: %#v %v", req, err)
	}
	req, err = Parse([]string{"messages", "--as", "codex-1", "--json"}, nil, nil)
	if err != nil || req.MessageCommand != "messages" || req.MessageAs != "codex-1" || !req.JSON {
		t.Fatalf("messages --as: %#v %v", req, err)
	}
	for _, bad := range [][]string{
		{"tell", "--as", "codex-1"},
		{"tell", "--as", "codex-1", "--cwd", root, "answer"},
		{"tell", id, "--as", "codex-1", "answer"},
		{"tell", "--as", "../bad", "answer"},
		{"inbox", "--as"},
		{"inbox", "--as", "codex-1", "extra"},
		{"inbox", "--as", "../bad"},
		{"messages", "--as", "codex-1", "--cwd", root},
		{"messages", "--as", "codex-1", "extra"},
	} {
		if _, err := Parse(bad, nil, nil); err == nil {
			t.Fatalf("accepted %v", bad)
		}
	}
}
