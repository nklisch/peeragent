package input

import (
	"strings"
	"testing"

	"github.com/nklisch/peeragent/internal/jobs"
)

func TestIndexedDirectoriesAndExplicitOverride(t *testing.T) {
	t.Setenv("PEERAGENT_STATE_DIR", t.TempDir())
	cwd := t.TempDir()
	const id = "20000101T000000Z-12345678"
	if err := jobs.IndexJob(id, cwd); err != nil {
		t.Fatal(err)
	}
	if err := jobs.IndexSession("codex", "session-lookup", cwd); err != nil {
		t.Fatal(err)
	}
	for _, flag := range []string{"--status", "--wait", "--result", "--cancel", "--resume"} {
		value := id
		tail := []string{}
		if flag == "--resume" {
			value = "session-lookup"
			tail = []string{"continue"}
		}
		args := append([]string{flag, value}, tail...)
		req, err := Parse(args, nil, fixedCWD)
		if err != nil || req.CWD != cwd {
			t.Fatalf("%s indexed cwd = %q, %v", flag, req.CWD, err)
		}
		args = append(args, "--cwd", "/explicit")
		req, err = Parse(args, nil, fixedCWD)
		if err != nil || req.CWD != absoluteFixturePath(t, "/explicit") {
			t.Fatalf("%s override = %q, %v", flag, req.CWD, err)
		}
	}
}

func TestResumeJobFromIndex(t *testing.T) {
	t.Setenv("PEERAGENT_STATE_DIR", t.TempDir())
	entry := jobs.IndexedJob{ID: "20261220T132628Z-29fed545", Agent: "codex", Model: "gpt-6.1-terra", AgentSession: "original-session", SessionAccount: "original-account", CWD: t.TempDir()}
	if _, err := jobs.WriteIndexedJob(entry); err != nil {
		t.Fatal(err)
	}
	replacement := t.TempDir()
	args := []string{"--resume", entry.ID, "--async", "--cwd", replacement, "continue"}
	req, err := Parse(append(args, "--agent", "codex", "--model", "terra"), nil, fixedCWD)
	if err != nil || req.Agent != entry.Agent || req.Model != entry.Model || req.Resume != entry.AgentSession || req.ResumeAccount != entry.SessionAccount || req.CWD != replacement {
		t.Fatalf("resume = %#v, %v", req, err)
	}
	for _, flags := range [][]string{{"--agent", "gemini"}, {"--model", "sol"}} {
		if _, err := Parse(append(args, flags...), nil, fixedCWD); err == nil || !strings.Contains(err.Error(), flags[0]) {
			t.Fatalf("conflicting %q: %v", flags, err)
		}
	}
	for _, session := range []string{"", "20261220T201310Z-7033e608"} {
		entry.AgentSession = session
		if _, err := jobs.WriteIndexedJob(entry); err != nil {
			t.Fatal(err)
		}
		if _, err := Parse(args, nil, fixedCWD); err == nil {
			t.Fatalf("accepted invalid recorded session %q", session)
		}
	}
}
