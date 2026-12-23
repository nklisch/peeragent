package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"

	"github.com/nklisch/peeragent/internal/agypool"
	"github.com/nklisch/peeragent/internal/claudepool"
	"github.com/nklisch/peeragent/internal/codexpool"
	"github.com/nklisch/peeragent/internal/input"
	"github.com/nklisch/peeragent/internal/jobs"
	"github.com/nklisch/peeragent/internal/poolpage"
)

// serviceName is the systemd user unit install-service writes.
const serviceName = "peeragent-agy-pool.service"

// poolServe runs the account pool's page on 127.0.0.1 until interrupted.
func poolServe(ctx context.Context, out io.Writer, store agypool.Store, pool *input.PoolRequest) error {
	var open func(string) error
	if !pool.NoBrowser && browserAvailable() {
		open = openBrowser
	}
	exe, _ := os.Executable()
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	var codexStore *codexpool.Store
	if cs, err := codexpool.Open(); err == nil {
		_, _ = cs.EnsureAdopted()
		codexStore = &cs
	}
	claudeStore, err := claudepool.Open()
	if err != nil {
		return err
	}
	opts := poolpage.Options{
		ClaudeStore:       &claudeStore,
		ClaudeSavedResets: claudeStore.ReadSavedResets,
		Store:             store,
		CodexStore:        codexStore,
		OpenLink:          open,
		Probe:             store.ProbeQuota,
		PrimeProbe:        store.ProbeQuotaFor,
		Prime: func(ctx context.Context, account, group string) error {
			return store.RunPrimeJob(ctx, exe, account, group)
		},
	}
	if codexStore != nil {
		cs := *codexStore
		opts.CodexProbe = cs.ProbeQuota
		opts.CodexPrimeProbe = cs.ProbeQuotaFor
		opts.CodexPrime = func(ctx context.Context, account, group string) error {
			return cs.RunPrimeJob(ctx, exe, account, group)
		}
	}
	opts.Center = poolpage.LoadCenter()
	server, err := poolpage.New(opts, pool.Port)
	if err != nil {
		return err
	}
	listener, err := poolpage.Listen(pool.Port)
	if err != nil {
		return err
	}
	url := fmt.Sprintf("http://127.0.0.1:%d/", pool.Port)
	fmt.Fprintf(out, "The account pool's page is at %s (pool: %s). Stop it with Ctrl+C.\n", url, store.Root)
	fmt.Fprintf(out, "T3 Code can show the same accounts: add the HTTP source %st3/quota.json\n", url)
	if pool.Open && browserAvailable() {
		if err := openBrowser(url); err != nil {
			fmt.Fprintf(out, "Could not open the browser (%v); open %s yourself.\n", err, url)
		}
	}
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	return server.Serve(ctx, listener)
}

// poolInstallService keeps the page running without a terminal: a systemd
// user unit on Linux, enabled and started; elsewhere it says how to start it.
func poolInstallService(out io.Writer, store agypool.Store, pool *input.PoolRequest) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	command := fmt.Sprintf("%s agy-pool serve --port %d", exe, pool.Port)
	switch runtime.GOOS {
	case "linux":
	case "windows":
		fmt.Fprintf(out, "Windows has no user service here. To start the page at sign-in, make a shortcut in shell:startup (Win+R, shell:startup) whose target is:\n  %s\nor start it now with:\n  start \"\" /min %s\nThen open http://127.0.0.1:%d/\n", command, command, pool.Port)
		return nil
	default:
		fmt.Fprintf(out, "install-service writes a systemd user unit, which this system does not have. Start the page with:\n  %s\nand keep it running with your system's login items. Then open http://127.0.0.1:%d/\n", command, pool.Port)
		return nil
	}
	unit := serviceUnit(exe, pool.Port, store.Root)
	dir, err := userUnitDir()
	if err != nil {
		return err
	}
	path := filepath.Join(dir, serviceName)
	if pool.DryRun {
		fmt.Fprintf(out, "Would write %s:\n\n%s\nthen run: systemctl --user daemon-reload && systemctl --user enable --now %s\n", path, unit, serviceName)
		return nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if err := jobs.AtomicWriteFile(path, []byte(unit), 0o644); err != nil {
		return err
	}
	fmt.Fprintf(out, "Wrote %s.\n", path)
	for _, args := range [][]string{{"--user", "daemon-reload"}, {"--user", "enable", "--now", serviceName}, {"--user", "restart", serviceName}} {
		if output, err := exec.Command("systemctl", args...).CombinedOutput(); err != nil {
			return fmt.Errorf("systemctl %s: %v: %s", strings.Join(args, " "), err, strings.TrimSpace(string(output)))
		}
	}
	fmt.Fprintf(out, "The page runs as the user service %s and starts at login: http://127.0.0.1:%d/\n", serviceName, pool.Port)
	fmt.Fprintf(out, "Its log: journalctl --user -u %s. Stop it: systemctl --user disable --now %s\n", serviceName, serviceName)
	return nil
}

// serviceUnit is the unit's text. It carries this shell's PATH so the
// service finds agy, and the pool's folder when it is not the default.
func serviceUnit(exe string, port int, root string) string {
	var b strings.Builder
	b.WriteString("[Unit]\nDescription=peeragent: the Antigravity account pool's page\nAfter=default.target\n\n[Service]\n")
	fmt.Fprintf(&b, "ExecStart=%s agy-pool serve --port %d --no-browser\n", systemdQuote(exe), port)
	if path := os.Getenv("PATH"); path != "" {
		fmt.Fprintf(&b, "Environment=%s\n", systemdQuote("PATH="+path))
	}
	if defaultRoot, err := defaultPoolRoot(); err != nil || defaultRoot != root {
		fmt.Fprintf(&b, "Environment=%s\n", systemdQuote(agypool.RootEnv+"="+root))
	}
	b.WriteString("Restart=on-failure\nRestartSec=5\n\n[Install]\nWantedBy=default.target\n")
	return b.String()
}

func defaultPoolRoot() (string, error) {
	base, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "peeragent", "agy-pool"), nil
}

func userUnitDir() (string, error) {
	if dir := os.Getenv("XDG_CONFIG_HOME"); dir != "" {
		return filepath.Join(dir, "systemd", "user"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", errors.New("find the home folder for the user service")
	}
	return filepath.Join(home, ".config", "systemd", "user"), nil
}

// systemdQuote quotes a word for a unit file: double quotes, with
// backslashes, quotes, percent and dollar signs escaped.
func systemdQuote(word string) string {
	if word != "" && !strings.ContainsAny(word, " \t\"'\\%$") {
		return word
	}
	return strconv.Quote(strings.NewReplacer("%", "%%", "$", "$$").Replace(word))
}
