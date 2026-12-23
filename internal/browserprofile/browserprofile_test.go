package browserprofile

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

type fakeFileInfo struct {
	name string
	dir  bool
}

func (f fakeFileInfo) Name() string       { return f.name }
func (f fakeFileInfo) Size() int64        { return 0 }
func (f fakeFileInfo) Mode() fs.FileMode  { return 0o755 }
func (f fakeFileInfo) ModTime() time.Time { return time.Time{} }
func (f fakeFileInfo) IsDir() bool        { return f.dir }
func (f fakeFileInfo) Sys() any           { return nil }

func fakeStat(files ...string) func(string) (os.FileInfo, error) {
	set := make(map[string]bool, len(files))
	for _, f := range files {
		set[f] = true
	}
	return func(path string) (os.FileInfo, error) {
		if set[path] {
			return fakeFileInfo{name: filepath.Base(path)}, nil
		}
		return nil, os.ErrNotExist
	}
}

func fakeLookPath(entries map[string]string) func(string) (string, error) {
	return func(name string) (string, error) {
		if p, ok := entries[name]; ok {
			return p, nil
		}
		return "", os.ErrNotExist
	}
}

func fakeEnv(entries map[string]string) func(string) string {
	return func(key string) string { return entries[key] }
}

func TestFindBrowserLinux(t *testing.T) {
	d := detector{
		goos:     "linux",
		getenv:   fakeEnv(nil),
		lookPath: fakeLookPath(map[string]string{"brave-browser": "/usr/bin/brave-browser", "chromium": "/usr/bin/chromium"}),
		stat:     fakeStat(),
		userHome: func() (string, error) { return "/home/tester", nil },
	}
	got, err := d.find()
	if err != nil {
		t.Fatalf("find: %v", err)
	}
	if got != "/usr/bin/chromium" {
		t.Fatalf("got %q, want /usr/bin/chromium (preferred over brave-browser)", got)
	}

	// Fallback path when PATH has nothing.
	d.lookPath = fakeLookPath(nil)
	d.stat = fakeStat("/snap/bin/chromium")
	got, err = d.find()
	if err != nil || got != "/snap/bin/chromium" {
		t.Fatalf("fallback: got (%q, %v), want (/snap/bin/chromium, nil)", got, err)
	}

	// Missing browser is reported clearly.
	d.stat = fakeStat()
	_, err = d.find()
	if !errors.Is(err, ErrNoBrowser) {
		t.Fatalf("missing browser: got %v, want ErrNoBrowser", err)
	}
}

func TestFindBrowserWindows(t *testing.T) {
	env := map[string]string{
		"LOCALAPPDATA":      `C:\Users\Tester\AppData\Local`,
		"PROGRAMFILES":      `C:\Program Files`,
		"PROGRAMFILES(X86)": `C:\Program Files (x86)`,
	}
	// Edge present under Program Files (x86), Chrome under LocalAppData -> prefers Chrome.
	d := detector{
		goos:     "windows",
		getenv:   fakeEnv(env),
		lookPath: fakeLookPath(nil),
		stat: fakeStat(
			`C:\Program Files (x86)\Microsoft\Edge\Application\msedge.exe`,
			`C:\Users\Tester\AppData\Local\Google\Chrome\Application\chrome.exe`,
		),
		userHome: func() (string, error) { return `C:\Users\Tester`, nil },
	}
	got, err := d.find()
	if err != nil {
		t.Fatalf("windows find: %v", err)
	}
	want := `C:\Users\Tester\AppData\Local\Google\Chrome\Application\chrome.exe`
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}

	// Only Edge installed (standard Windows 10/11 default).
	d.stat = fakeStat(`C:\Program Files (x86)\Microsoft\Edge\Application\msedge.exe`)
	got, err = d.find()
	if err != nil || got != `C:\Program Files (x86)\Microsoft\Edge\Application\msedge.exe` {
		t.Fatalf("edge fallback: got (%q, %v)", got, err)
	}

	// Nothing installed on Windows.
	d.stat = fakeStat()
	_, err = d.find()
	if !errors.Is(err, ErrNoBrowser) {
		t.Fatalf("windows missing browser: got %v, want ErrNoBrowser", err)
	}
}

func TestFindBrowserDarwin(t *testing.T) {
	d := detector{
		goos:     "darwin",
		getenv:   fakeEnv(nil),
		lookPath: fakeLookPath(nil),
		stat:     fakeStat("/Applications/Brave Browser.app/Contents/MacOS/Brave Browser"),
		userHome: func() (string, error) { return "/Users/tester", nil },
	}
	got, err := d.find()
	if err != nil || got != "/Applications/Brave Browser.app/Contents/MacOS/Brave Browser" {
		t.Fatalf("darwin find: got (%q, %v)", got, err)
	}
}

func TestFindBrowserOverride(t *testing.T) {
	d := detector{
		goos:     "linux",
		getenv:   fakeEnv(map[string]string{EnvBrowser: "/opt/custom/chrome"}),
		lookPath: fakeLookPath(nil),
		stat:     fakeStat("/opt/custom/chrome"),
		userHome: func() (string, error) { return "/home/tester", nil },
	}
	got, err := d.find()
	if err != nil || got != "/opt/custom/chrome" {
		t.Fatalf("override path: got (%q, %v)", got, err)
	}

	d.stat = fakeStat()
	_, err = d.find()
	if err == nil || !strings.Contains(err.Error(), EnvBrowser) {
		t.Fatalf("missing override: got %v", err)
	}
}

func TestEnsureProfileDirPermissionsAndSafety(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("PEERAGENT_STATE_DIR", stateDir)

	dir, created, err := EnsureProfileDir("claude", "acct-alpha")
	if err != nil {
		t.Fatalf("EnsureProfileDir: %v", err)
	}
	if !created {
		t.Fatal("expected created=true on first call")
	}
	want := filepath.Join(stateDir, "browser-profiles", "claude", "acct-alpha")
	if dir != want {
		t.Fatalf("dir = %q, want %q", dir, want)
	}
	if runtime.GOOS != "windows" {
		for _, p := range []string{
			filepath.Join(stateDir, "browser-profiles"),
			filepath.Join(stateDir, "browser-profiles", "claude"),
			dir,
		} {
			info, err := os.Stat(p)
			if err != nil {
				t.Fatalf("stat %s: %v", p, err)
			}
			if perm := info.Mode().Perm(); perm != 0o700 {
				t.Fatalf("%s mode = %04o, want 0700", p, perm)
			}
		}
	}

	dir2, created2, err := EnsureProfileDir("claude", "acct-alpha")
	if err != nil || dir2 != dir || created2 {
		t.Fatalf("second call: (%q, %v, %v)", dir2, created2, err)
	}

	for _, bad := range []string{"", "../escape", "a/b", "foo@example.com", ".hidden"} {
		if _, _, err := EnsureProfileDir("claude", bad); err == nil {
			t.Fatalf("accepted invalid key %q", bad)
		}
	}

	if runtime.GOOS != "windows" {
		target := t.TempDir()
		linkPath := filepath.Join(stateDir, "browser-profiles", "claude", "symlinked")
		if err := os.Symlink(target, linkPath); err != nil {
			t.Fatal(err)
		}
		if _, _, err := EnsureProfileDir("claude", "symlinked"); err == nil {
			t.Fatal("accepted symlinked profile directory")
		}
	}
}

func TestBuildArgsOrdinaryWindowOnly(t *testing.T) {
	args, err := BuildArgs(LaunchOptions{
		ProfileDir: "/tmp/profiles/alpha",
		WindowName: "Claude — alpha",
		URL:        "https://claude.ai/new#settings/usage",
	})
	if err != nil {
		t.Fatalf("BuildArgs: %v", err)
	}
	want := []string{
		"--user-data-dir=/tmp/profiles/alpha",
		"--no-first-run",
		"--no-default-browser-check",
		"--new-window",
		"--window-name=Claude — alpha",
		"https://claude.ai/new#settings/usage",
	}
	if !slices.Equal(args, want) {
		t.Fatalf("args = %q, want %q", args, want)
	}
	joined := strings.Join(args, " ")
	for _, forbidden := range []string{"remote-debugging", "load-extension", "disable-web-security"} {
		if strings.Contains(joined, forbidden) {
			t.Fatalf("unexpected switch %q in %q", forbidden, joined)
		}
	}
}

func TestStartFakeBrowserWaitAndDetach(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake browser test runs on Unix")
	}
	dir := t.TempDir()
	logPath := filepath.Join(dir, "args.txt")
	fakeBin := filepath.Join(dir, "fake-chrome")
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > " + logPath + "\n"
	if err := os.WriteFile(fakeBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	profileDir := filepath.Join(dir, "profile")
	if err := os.MkdirAll(profileDir, 0o700); err != nil {
		t.Fatal(err)
	}
	proc, err := Start(LaunchOptions{
		Browser:    fakeBin,
		ProfileDir: profileDir,
		WindowName: "Claude — alpha",
		URL:        "http://127.0.0.1:9999/usage",
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := proc.Wait(); err != nil {
		t.Fatalf("Wait: %v", err)
	}
	raw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	out := string(raw)
	for _, want := range []string{"--user-data-dir=" + profileDir, "--window-name=Claude — alpha", "http://127.0.0.1:9999/usage"} {
		if !strings.Contains(out, want) {
			t.Fatalf("fake browser args missing %q:\n%s", want, out)
		}
	}
}

func TestWrapCommandSystemdScopeAndFallbacks(t *testing.T) {
	args := []string{"--user-data-dir=/tmp/p", "--new-window", "https://claude.ai/new#settings/usage"}

	// Linux with working systemd-run wraps in a transient user scope.
	d := detector{
		goos:            "linux",
		lookPath:        fakeLookPath(map[string]string{"systemd-run": "/usr/bin/systemd-run"}),
		canSystemdScope: func(string) bool { return true },
	}
	name, got := d.wrapCommand("/usr/bin/google-chrome", args)
	want := append([]string{"--user-data-dir=/tmp/p", "--new-window", "https://claude.ai/new#settings/usage"}, nil...)
	wantWrapped := append([]string{"--user", "--scope", "--quiet", "--collect", "--description=" + scopeDescription, "--", "/usr/bin/google-chrome"}, want...)
	if name != "/usr/bin/systemd-run" || !slices.Equal(got, wantWrapped) {
		t.Fatalf("linux with systemd-run: got (%q, %q), want (%q, %q)", name, got, "/usr/bin/systemd-run", wantWrapped)
	}

	// Linux where systemd-run probe fails falls back to plain start.
	d.canSystemdScope = func(string) bool { return false }
	name, got = d.wrapCommand("/usr/bin/google-chrome", args)
	if name != "/usr/bin/google-chrome" || !slices.Equal(got, args) {
		t.Fatalf("linux probe failed: got (%q, %q)", name, got)
	}

	// Linux without systemd-run on PATH falls back to plain start.
	d.lookPath = fakeLookPath(nil)
	name, got = d.wrapCommand("/usr/bin/google-chrome", args)
	if name != "/usr/bin/google-chrome" || !slices.Equal(got, args) {
		t.Fatalf("linux no systemd-run: got (%q, %q)", name, got)
	}

	// Windows and macOS always launch directly.
	for _, goos := range []string{"windows", "darwin"} {
		d2 := detector{
			goos:            goos,
			lookPath:        fakeLookPath(map[string]string{"systemd-run": "/usr/bin/systemd-run"}),
			canSystemdScope: func(string) bool { return true },
		}
		name, got = d2.wrapCommand("chrome.exe", args)
		if name != "chrome.exe" || !slices.Equal(got, args) {
			t.Fatalf("%s: got (%q, %q)", goos, name, got)
		}
	}
}

func TestStartLinuxMovesChildOutOfCallerCgroupWhenSystemdRunWorks(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux-only cgroup scope test")
	}
	systemdRun, err := defaultDetector.lookPath("systemd-run")
	if err != nil || !probeSystemdScope(systemdRun) {
		t.Skip("systemd-run --user --scope unavailable in this environment")
	}
	parentCgroup, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		t.Skipf("cannot read /proc/self/cgroup: %v", err)
	}
	dir := t.TempDir()
	cgroupFile := filepath.Join(dir, "child.cgroup")
	fakeBin := filepath.Join(dir, "fake-chrome")
	script := "#!/bin/sh\ncat /proc/self/cgroup > " + cgroupFile + "\n"
	if err := os.WriteFile(fakeBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	profileDir := filepath.Join(dir, "profile")
	if err := os.MkdirAll(profileDir, 0o700); err != nil {
		t.Fatal(err)
	}
	proc, err := Start(LaunchOptions{
		Browser:    fakeBin,
		ProfileDir: profileDir,
		WindowName: "Claude — scope-check",
		URL:        "http://127.0.0.1:9999/usage",
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := proc.Wait(); err != nil {
		t.Fatalf("Wait: %v", err)
	}
	childCgroup, err := os.ReadFile(cgroupFile)
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(childCgroup)) == strings.TrimSpace(string(parentCgroup)) {
		t.Fatalf("child stayed in caller cgroup %q", strings.TrimSpace(string(childCgroup)))
	}
	if !strings.Contains(string(childCgroup), ".scope") {
		t.Fatalf("expected transient systemd scope cgroup, got %q", strings.TrimSpace(string(childCgroup)))
	}
}
