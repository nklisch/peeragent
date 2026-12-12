package claudepool

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

const loopback = "127.0.0.1:0"

type rehearsal struct {
	Store
	home, source string
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func scratch(t *testing.T, labels ...string) rehearsal {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("Linux disk store")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("PEERAGENT_CLAUDE_POOL_DIR", "")
	t.Setenv("PATH", home)
	t.Setenv("ANTHROPIC_BASE_URL", "unused")
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "unused")
	s, err := Open()
	must(t, err)
	src := filepath.Join(home, ".claude-unlimited")
	f := rehearsal{s, home, src}
	must(t, os.MkdirAll(filepath.Join(src, "secrets"), 0700))
	var profiles []map[string]any
	for i, n := range labels {
		id := "p" + strconv.Itoa(i)
		profiles = append(profiles, map[string]any{"id": id, "name": n, "kind": "oauth", "account_uuid": "uuid-" + id, "plan": "max", "enabled": true, "automatic": true, "priority": i, "switch_threshold": 80, "weekly_switch_threshold": 92})
		must(t, writeRecord(f.original(id), savedLogin{"test-" + id, "refresh-" + id, time.Now().Add(time.Hour).UnixMilli()}))
	}
	profiles = append(profiles, map[string]any{"kind": "api"}, map[string]any{"kind": "codex"})
	must(t, writeRecord(filepath.Join(src, "config.json"), map[string]any{"profiles": profiles}))
	must(t, privateWrite(filepath.Join(src, "placeholder_token"), []byte("local-test")))
	must(t, writeRecord(filepath.Join(src, "session_tokens.json"), map[string]grant{
		"strict": {Profile: "p0", Created: time.Now()}, "other": {Profile: "other", Created: time.Now()},
		"spread": {Mode: "distribute", Created: time.Now()}, "expired": {Profile: "p1", Created: time.Now().Add(-31 * 24 * time.Hour)},
	}))
	f.cli(t, "")
	return f
}

func (f rehearsal) cli(t *testing.T, before string) {
	t.Helper()
	script := `#!/bin/sh
set -eu
test "$CLAUDE_CONFIG_DIR" -ef .
test -z "${ANTHROPIC_BASE_URL-}${ANTHROPIC_AUTH_TOKEN-}"
test -f .credentials.json
read -r line
case "$line" in *get_usage*skip_behaviors*) ;; *) exit 1;; esac
` + before + `
echo '{"type":"control_response","response":{"request_id":"meter","subtype":"success","response":{"rate_limits_available":true,"rate_limits":{"five_hour":{"utilization":14},"seven_day":{"utilization":40},"model_scoped":[{"display_name":"Fable","utilization":22}]}}}}'
`
	must(t, os.WriteFile(filepath.Join(f.home, "claude"), []byte(script), 0700))
}

func (f rehearsal) original(id string) string {
	return filepath.Join(f.source, "secrets", digest(id)+".cred")
}

func (f rehearsal) move(t *testing.T, back bool) {
	t.Helper()
	must(t, f.transfer(context.Background(), loopback, back))
}

func (f rehearsal) view(t *testing.T) View {
	t.Helper()
	v, err := f.Snapshot(time.Now())
	must(t, err)
	return v
}

func (f rehearsal) ready(t *testing.T) {
	t.Helper()
	f.move(t, false)
	for _, a := range f.view(t).Accounts {
		ok, err := f.Probe(t.Context(), a.Name)
		must(t, err)
		if !ok {
			t.Fatal("fixture probe skipped")
		}
	}
}

func TestTransferRoundTrip(t *testing.T) {
	f := scratch(t, "blue", "private@example.invalid")
	f.move(t, false)
	f.move(t, false)
	v := f.view(t)
	if len(v.Accounts) != 2 || v.Accounts[0].Name != "blue" || v.Accounts[0].Limits["weekly"] != 92 || v.Accounts[0].Limits["5h"] != 80 || v.Gateway {
		t.Fatal("profile settings lost")
	}
	b, err := json.Marshal(v)
	must(t, err)
	for _, s := range []string{"private@", "uuid-", "test-p", "refresh-", digest("p0")} {
		if strings.Contains(string(b), s) {
			t.Fatal("private data in view")
		}
	}
	for i, a := range v.Accounts {
		id := "p" + strconv.Itoa(i)
		raw, err := os.ReadFile(f.original(id))
		must(t, err)
		if string(raw) != deleted {
			t.Fatal("source still usable")
		}
		dir := f.ManagedAccountDir(a.Name)
		info, err := os.Stat(filepath.Join(dir, credentials))
		must(t, err)
		if info.Mode().Perm() != 0600 {
			t.Fatal("unsafe login mode")
		}
		c, err := readLogin(dir)
		must(t, err)
		if c.Access != "test-"+id || c.Refresh != "refresh-"+id || identity(dir) != "uuid-"+id {
			t.Fatal("wrong native login")
		}
	}
	c := savedLogin{"renewed", "rotated", time.Now().Add(time.Hour).UnixMilli()}
	must(t, writeRecord(filepath.Join(f.ManagedAccountDir("blue"), credentials), c.native("max")))
	f.move(t, true)
	raw, err := os.ReadFile(f.original("p0"))
	must(t, err)
	var got savedLogin
	if json.Unmarshal(raw, &got) != nil || got != c || len(f.view(t).Accounts) != 0 {
		t.Fatal("rollback did not return current login")
	}
	if _, err = readLogin(f.ManagedAccountDir("blue")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("two owners")
	}
	f.move(t, false)
}

func TestImportRefusesLiveOrAmbiguousStore(t *testing.T) {
	for _, kind := range []string{"socket", "pid", "missing", "malformed", "collision", "symlink", "duplicate"} {
		t.Run(kind, func(t *testing.T) {
			f := scratch(t, "blue", "green")
			addr := loopback
			switch kind {
			case "socket":
				ln, err := net.Listen("tcp4", loopback)
				must(t, err)
				defer ln.Close()
				addr = ln.Addr().String()
			case "pid":
				must(t, privateWrite(filepath.Join(f.source, "daemon.pid"), []byte(strconv.Itoa(os.Getpid()))))
			case "missing":
				must(t, os.Remove(f.original("p1")))
			case "malformed":
				must(t, privateWrite(f.original("p1"), []byte("test-private")))
			case "collision":
				must(t, os.MkdirAll(f.ManagedAccountDir("green"), 0700))
			case "symlink":
				must(t, os.Remove(f.original("p1")))
				must(t, os.Symlink(f.original("p0"), f.original("p1")))
			case "duplicate":
				data, err := os.ReadFile(f.original("p0"))
				must(t, err)
				must(t, privateWrite(f.original("p1"), data))
			}
			err := f.transfer(t.Context(), addr, false)
			if err == nil || strings.Contains(err.Error(), "test-") || strings.Contains(err.Error(), "green") {
				t.Fatal("unsafe import")
			}
			if (kind == "socket" || kind == "pid") && err != busy {
				t.Fatal("expected live daemon refusal")
			}
			raw, err := os.ReadFile(f.original("p0"))
			must(t, err)
			if string(raw) == deleted || len(f.view(t).Accounts) != 0 {
				t.Fatal("partial preflight")
			}
		})
	}
}

func TestInterruptedMoveResumes(t *testing.T) {
	f := scratch(t, "blue", "green")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if f.transfer(ctx, loopback, false) != interrupted || !f.moving() {
		t.Fatal("unfinished batch not fenced")
	}
	if _, err := f.Probe(t.Context(), "blue"); err != interrupted {
		t.Fatal("probe admitted")
	}
	f.move(t, false)
	if f.moving() {
		t.Fatal("move still fenced")
	}
}
