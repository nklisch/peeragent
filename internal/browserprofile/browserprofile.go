// Package browserprofile opens an ordinary Chromium-family browser window with
// a dedicated per-account profile folder under peeragent's state directory.
//
// It never reads or writes cookies, passwords, sessions, or page content, and
// passes no remote debugging, extension, or scripting flags.
package browserprofile

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/nklisch/peeragent/internal/jobs"
)

// EnvBrowser optionally pins the Chromium-family browser executable to use.
const EnvBrowser = "PEERAGENT_BROWSER"

// ErrNoBrowser reports that no supported Chromium-family browser was found.
var ErrNoBrowser = errors.New("no Chromium-family browser found (looked for Google Chrome, Chromium, Brave, Microsoft Edge, and Vivaldi); install one or set " + EnvBrowser + " to its path")

// LaunchOptions configures a single browser window launch.
type LaunchOptions struct {
	// Browser overrides runtime browser discovery when non-empty.
	Browser string
	// ProfileDir is the dedicated --user-data-dir for this account.
	ProfileDir string
	// WindowName names the browser window via --window-name.
	WindowName string
	// URL is the page to open.
	URL string
	// ExtraArgs are optional test-only switches appended before the URL.
	ExtraArgs []string
}

// Process wraps a started browser command so callers can either wait for the
// window to close or detach and reap it in the background.
type Process struct {
	Browser string
	Args    []string
	cmd     *exec.Cmd
}

// Wait blocks until the launched browser process exits.
func (p *Process) Wait() error {
	if p == nil || p.cmd == nil {
		return nil
	}
	return p.cmd.Wait()
}

// Detach reaps the browser process in the background so long-lived callers
// (such as the local accounts page server) do not accumulate zombies.
func (p *Process) Detach() {
	if p == nil || p.cmd == nil {
		return
	}
	cmd := p.cmd
	p.cmd = nil
	go func() { _ = cmd.Wait() }()
}

// detector isolates OS/filesystem seams so discovery is testable across
// Linux, Windows, and macOS from any host.
type detector struct {
	goos            string
	getenv          func(string) string
	lookPath        func(string) (string, error)
	stat            func(string) (os.FileInfo, error)
	userHome        func() (string, error)
	canSystemdScope func(systemdRun string) bool
}

var defaultDetector = detector{
	goos:            runtime.GOOS,
	getenv:          os.Getenv,
	lookPath:        exec.LookPath,
	stat:            os.Stat,
	userHome:        os.UserHomeDir,
	canSystemdScope: probeSystemdScope,
}

const scopeDescription = "peeragent account browser window"

func probeSystemdScope(systemdRun string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, systemdRun, "--user", "--scope", "--quiet", "--collect", "--", "true")
	cmd.Stdin = nil
	cmd.Stdout = nil
	cmd.Stderr = nil
	return cmd.Run() == nil
}

// wrapCommand isolates a Linux browser launch in its own transient user
// systemd scope when systemd-run works. Without this, a browser started from
// the accounts page's systemd user service (KillMode=control-group) leaves its
// renderer/page processes inside the service cgroup, so a service restart or
// deploy crashes the open page. Elsewhere (or when systemd-run is unavailable)
// it falls back to launching the browser directly. The scope names itself:
// by default systemd logs the whole command, account identity included.
func (d detector) wrapCommand(browser string, args []string) (string, []string) {
	if d.goos != "linux" {
		return browser, args
	}
	systemdRun, err := d.lookPath("systemd-run")
	if err != nil {
		return browser, args
	}
	if d.canSystemdScope != nil && !d.canSystemdScope(systemdRun) {
		return browser, args
	}
	wrapped := make([]string, 0, len(args)+7)
	wrapped = append(wrapped, "--user", "--scope", "--quiet", "--collect", "--description="+scopeDescription, "--", browser)
	wrapped = append(wrapped, args...)
	return systemdRun, wrapped
}

// FindBrowser locates an installed Chromium-family browser at run time.
func FindBrowser() (string, error) {
	return defaultDetector.find()
}

func (d detector) find() (string, error) {
	if override := strings.TrimSpace(d.getenv(EnvBrowser)); override != "" {
		return d.resolveOverride(override)
	}
	switch d.goos {
	case "windows":
		return d.findWindows()
	case "darwin":
		return d.findDarwin()
	default:
		return d.findUnix()
	}
}

func (d detector) resolveOverride(override string) (string, error) {
	if strings.ContainsAny(override, `/\`) {
		if d.isFile(override) {
			return override, nil
		}
		return "", fmt.Errorf("%s=%q: browser executable not found", EnvBrowser, override)
	}
	path, err := d.lookPath(override)
	if err != nil {
		return "", fmt.Errorf("%s=%q: browser executable not found on PATH", EnvBrowser, override)
	}
	return path, nil
}

func (d detector) isFile(path string) bool {
	info, err := d.stat(path)
	return err == nil && !info.IsDir()
}

func (d detector) findUnix() (string, error) {
	names := []string{
		"google-chrome",
		"google-chrome-stable",
		"chromium",
		"chromium-browser",
		"brave-browser",
		"brave",
		"microsoft-edge",
		"microsoft-edge-stable",
		"vivaldi",
		"vivaldi-stable",
		"google-chrome-beta",
		"google-chrome-unstable",
		"brave-browser-beta",
		"microsoft-edge-beta",
	}
	for _, name := range names {
		if path, err := d.lookPath(name); err == nil {
			return path, nil
		}
	}
	fallbacks := []string{
		"/usr/bin/google-chrome",
		"/usr/bin/google-chrome-stable",
		"/usr/bin/chromium",
		"/usr/bin/chromium-browser",
		"/usr/bin/brave-browser",
		"/usr/bin/microsoft-edge",
		"/usr/bin/vivaldi",
		"/snap/bin/chromium",
		"/snap/bin/brave",
	}
	for _, path := range fallbacks {
		if d.isFile(path) {
			return path, nil
		}
	}
	return "", ErrNoBrowser
}

func (d detector) findWindows() (string, error) {
	names := []string{
		"chrome.exe",
		"brave.exe",
		"chromium.exe",
		"vivaldi.exe",
		"msedge.exe",
	}
	for _, name := range names {
		if path, err := d.lookPath(name); err == nil {
			return path, nil
		}
	}
	roots := d.windowsRoots()
	relatives := []string{
		`Google\Chrome\Application\chrome.exe`,
		`BraveSoftware\Brave-Browser\Application\brave.exe`,
		`Chromium\Application\chrome.exe`,
		`Vivaldi\Application\vivaldi.exe`,
		`Microsoft\Edge\Application\msedge.exe`,
		`Google\Chrome Beta\Application\chrome.exe`,
		`Google\Chrome SxS\Application\chrome.exe`,
	}
	for _, rel := range relatives {
		for _, root := range roots {
			candidate := joinWindows(root, rel)
			if d.isFile(candidate) {
				return candidate, nil
			}
		}
	}
	return "", ErrNoBrowser
}

func (d detector) windowsRoots() []string {
	var roots []string
	add := func(dir string) {
		dir = strings.TrimSpace(dir)
		if dir == "" {
			return
		}
		for _, existing := range roots {
			if strings.EqualFold(existing, dir) {
				return
			}
		}
		roots = append(roots, dir)
	}
	if local := d.getenv("LOCALAPPDATA"); local != "" {
		add(local)
	} else if profile := d.getenv("USERPROFILE"); profile != "" {
		add(joinWindows(profile, `AppData\Local`))
	}
	if pf := d.getenv("PROGRAMFILES"); pf != "" {
		add(pf)
	} else {
		add(`C:\Program Files`)
	}
	if pfx86 := d.getenv("PROGRAMFILES(X86)"); pfx86 != "" {
		add(pfx86)
	} else {
		add(`C:\Program Files (x86)`)
	}
	return roots
}

func joinWindows(base, rel string) string {
	base = strings.TrimRight(base, `\/`)
	rel = strings.TrimLeft(rel, `\/`)
	if base == "" {
		return rel
	}
	return base + `\` + rel
}

func (d detector) findDarwin() (string, error) {
	bundles := []string{
		"Google Chrome.app/Contents/MacOS/Google Chrome",
		"Brave Browser.app/Contents/MacOS/Brave Browser",
		"Chromium.app/Contents/MacOS/Chromium",
		"Microsoft Edge.app/Contents/MacOS/Microsoft Edge",
		"Vivaldi.app/Contents/MacOS/Vivaldi",
	}
	roots := []string{"/Applications"}
	if home, err := d.userHome(); err == nil && home != "" {
		roots = append(roots, filepath.Join(home, "Applications"))
	}
	for _, rel := range bundles {
		for _, root := range roots {
			candidate := filepath.Join(root, rel)
			if d.isFile(candidate) {
				return candidate, nil
			}
		}
	}
	for _, name := range []string{"google-chrome", "chromium", "brave-browser", "microsoft-edge", "vivaldi"} {
		if path, err := d.lookPath(name); err == nil {
			return path, nil
		}
	}
	return "", ErrNoBrowser
}

// validSegment checks a single safe folder name under browser-profiles/.
func validSegment(s string) bool {
	if s == "" || len(s) > 120 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		alnum := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
		if i == 0 && !alnum {
			return false
		}
		if !alnum && c != '.' && c != '_' && c != '-' && c != '+' {
			return false
		}
	}
	return true
}

// ProfileDir returns the path to the dedicated browser profile directory for
// provider/key under peeragent's state folder, without creating it.
func ProfileDir(provider, key string) (string, error) {
	if !validSegment(provider) || !validSegment(key) {
		return "", fmt.Errorf("invalid browser profile path %q/%q", provider, key)
	}
	root, err := jobs.StateRoot()
	if err != nil {
		return "", fmt.Errorf("locate peeragent state folder: %w", err)
	}
	return filepath.Join(root, "browser-profiles", provider, key), nil
}

// EnsureProfileDir creates (if missing) the dedicated browser profile folder
// under peeragent's state folder with user-only permissions (0700 on Unix).
// created is true when the profile folder did not exist before this call.
func EnsureProfileDir(provider, key string) (dir string, created bool, err error) {
	dir, err = ProfileDir(provider, key)
	if err != nil {
		return "", false, err
	}
	root, err := jobs.StateRoot()
	if err != nil {
		return "", false, fmt.Errorf("locate peeragent state folder: %w", err)
	}
	if _, statErr := os.Lstat(dir); errors.Is(statErr, os.ErrNotExist) {
		created = true
	}
	parents := []string{
		root,
		filepath.Join(root, "browser-profiles"),
		filepath.Join(root, "browser-profiles", provider),
		dir,
	}
	for _, p := range parents {
		if err := os.MkdirAll(p, 0o700); err != nil {
			return "", false, fmt.Errorf("create browser profile folder: %w", err)
		}
		info, err := os.Lstat(p)
		if err != nil {
			return "", false, fmt.Errorf("check browser profile folder: %w", err)
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return "", false, fmt.Errorf("browser profile path %s is not a real directory", p)
		}
		if runtime.GOOS != "windows" && p != root {
			if err := os.Chmod(p, 0o700); err != nil {
				return "", false, fmt.Errorf("set permissions on browser profile folder: %w", err)
			}
		}
	}
	return dir, created, nil
}

// BuildArgs constructs the ordinary Chromium command-line arguments for a
// dedicated profile window. It passes no debugging, extension, or script flags.
func BuildArgs(opts LaunchOptions) ([]string, error) {
	if strings.TrimSpace(opts.ProfileDir) == "" {
		return nil, errors.New("browser profile directory is required")
	}
	if strings.TrimSpace(opts.URL) == "" {
		return nil, errors.New("target URL is required")
	}
	args := []string{
		"--user-data-dir=" + opts.ProfileDir,
		"--no-first-run",
		"--no-default-browser-check",
		"--new-window",
	}
	if name := strings.TrimSpace(opts.WindowName); name != "" {
		args = append(args, "--window-name="+name)
	}
	args = append(args, opts.ExtraArgs...)
	args = append(args, opts.URL)
	return args, nil
}

// Start launches an ordinary Chromium-family browser window and returns a
// handle to wait on or detach from the process.
func Start(opts LaunchOptions) (*Process, error) {
	browser := strings.TrimSpace(opts.Browser)
	if browser == "" {
		var err error
		browser, err = FindBrowser()
		if err != nil {
			return nil, err
		}
	}
	args, err := BuildArgs(opts)
	if err != nil {
		return nil, err
	}
	cmdName, cmdArgs := defaultDetector.wrapCommand(browser, args)
	cmd := exec.Command(cmdName, cmdArgs...)
	// Keep stdio detached from the caller so browser logs never pollute output
	// and detached windows never hold stdout/stderr pipes open.
	cmd.Stdin = nil
	cmd.Stdout = nil
	cmd.Stderr = nil
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start browser %s: %w", filepath.Base(browser), err)
	}
	return &Process{
		Browser: browser,
		Args:    args,
		cmd:     cmd,
	}, nil
}
