package executil

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

func TestLoadMachineConfigMissingAndDisabled(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing.json")
	t.Setenv(ConfigEnvVar, missing)
	cfg, err := LoadMachineConfig()
	if err != nil {
		t.Fatalf("missing config returned error: %v", err)
	}
	if len(cfg.PathPrepend) != 0 {
		t.Fatalf("PathPrepend = %#v, want empty", cfg.PathPrepend)
	}

	// PEERAGENT_CONFIG=off disables even a malformed file.
	bad := filepath.Join(t.TempDir(), "bad.json")
	if err := os.WriteFile(bad, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(ConfigEnvVar, "off")
	if cfg, err := LoadMachineConfig(); err != nil || len(cfg.PathPrepend) != 0 {
		t.Fatalf("off override: cfg=%#v err=%v", cfg, err)
	}
}

func TestLoadMachineConfigValidatesAndCleans(t *testing.T) {
	first := filepath.Join(t.TempDir(), "shims-a")
	second := filepath.Join(t.TempDir(), "shims-b")
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	content := `{"path_prepend": ["` + filepath.ToSlash(first) + `/", "` + filepath.ToSlash(second) + `", "` + filepath.ToSlash(first) + `"]}`
	if runtime.GOOS == "windows" {
		content = `{"path_prepend": [` + jsonQuote(first+`\`) + `,` + jsonQuote(second) + `,` + jsonQuote(first) + `]}`
	}
	if err := os.WriteFile(cfgPath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(ConfigEnvVar, cfgPath)
	cfg, err := LoadMachineConfig()
	if err != nil {
		t.Fatalf("valid config failed: %v", err)
	}
	want := []string{filepath.Clean(first), filepath.Clean(second)}
	if !reflect.DeepEqual(cfg.PathPrepend, want) {
		t.Fatalf("PathPrepend = %#v, want %#v", cfg.PathPrepend, want)
	}
}

func TestLoadMachineConfigRejectsBadFiles(t *testing.T) {
	abs := filepath.Join(t.TempDir(), "shims")
	sep := string(os.PathListSeparator)
	cases := []struct {
		name string
		body string
	}{
		{"empty", "   "},
		{"malformed", "{bad"},
		{"unknown-field", `{"shim_dir": "/tmp/x"}`},
		{"relative", `{"path_prepend": ["relative/shims"]}`},
		{"empty-entry", `{"path_prepend": [""]}`},
		{"path-list-sep", `{"path_prepend": [` + jsonQuote(abs+sep+abs) + `]}`},
		{"trailing-json", `{}{}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfgPath := filepath.Join(t.TempDir(), "config.json")
			if err := os.WriteFile(cfgPath, []byte(tc.body), 0o600); err != nil {
				t.Fatal(err)
			}
			t.Setenv(ConfigEnvVar, cfgPath)
			_, err := LoadMachineConfig()
			if err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
			if !strings.Contains(err.Error(), cfgPath) || !strings.Contains(err.Error(), ConfigEnvVar+"=off") {
				t.Fatalf("error %q should name config path and override", err)
			}
		})
	}
}

func TestApplyPathPrependPlacesDirsFirstAndDeduplicates(t *testing.T) {
	dirA := filepath.Join(t.TempDir(), "a")
	dirB := filepath.Join(t.TempDir(), "b")
	dirC := filepath.Join(t.TempDir(), "c")
	sep := string(os.PathListSeparator)

	base := []string{
		"HOME=/user",
		"PATH=" + strings.Join([]string{dirC, dirA, "/usr/bin"}, sep),
		PathPrependEnvVar + "=/stale",
	}
	got := applyPathPrepend(base, []string{dirA, dirB})
	envMap := map[string]string{}
	for _, kv := range got {
		k, v, _ := strings.Cut(kv, "=")
		envMap[k] = v
	}
	wantPath := strings.Join([]string{dirA, dirB, dirC, "/usr/bin"}, sep)
	if envMap["PATH"] != wantPath {
		t.Fatalf("PATH = %q, want %q", envMap["PATH"], wantPath)
	}
	wantPrepend := strings.Join([]string{dirA, dirB}, sep)
	if envMap[PathPrependEnvVar] != wantPrepend {
		t.Fatalf("%s = %q, want %q", PathPrependEnvVar, envMap[PathPrependEnvVar], wantPrepend)
	}
}

func TestOSRunnerAndInteractiveReceivePrependedPath(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell test")
	}
	shims := t.TempDir()
	ctx := WithPathPrepend(context.Background(), []string{shims})

	res, err := (OSRunner{}).Run(ctx, "/bin/sh", []string{"-c", `printf '%s\n%s\n' "$PATH" "$PEERAGENT_PATH_PREPEND"`}, t.TempDir(), "")
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("OSRunner: res=%#v err=%v", res, err)
	}
	lines := strings.Split(strings.TrimSpace(res.Stdout), "\n")
	if len(lines) != 2 || !strings.HasPrefix(lines[0], shims+":") || lines[1] != shims {
		t.Fatalf("OSRunner output = %#v, want PATH starting with %q", lines, shims)
	}

	proc, err := StartInteractive(ctx, InteractiveOptions{
		Name: "/bin/sh",
		Args: []string{"-c", `printf '%s\n%s\n' "$PATH" "$PEERAGENT_PATH_PREPEND"`},
		CWD:  t.TempDir(),
	})
	if err != nil {
		t.Fatalf("StartInteractive: %v", err)
	}
	code, err := proc.Finish(context.Background(), 5_000_000_000)
	if err != nil || code != 0 {
		t.Fatalf("Finish: code=%d err=%v stderr=%q", code, err, proc.Stderr())
	}
	lines = strings.Split(strings.TrimSpace(proc.Stdout()), "\n")
	if len(lines) != 2 || !strings.HasPrefix(lines[0], shims+":") || lines[1] != shims {
		t.Fatalf("StartInteractive output = %#v, want PATH starting with %q", lines, shims)
	}
}

func jsonQuote(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	return `"` + s + `"`
}
