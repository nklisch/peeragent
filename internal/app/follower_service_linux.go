//go:build linux

package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/nklisch/peeragent/internal/executil"
	"github.com/nklisch/peeragent/internal/heavy"
	"github.com/nklisch/peeragent/internal/jobs"
)

type systemdFollowerManager struct{}

func defaultFollowerManager() FollowerManager { return systemdFollowerManager{} }

func followerServiceDisabled() bool {
	if strings.EqualFold(strings.TrimSpace(os.Getenv(FollowerServiceEnvVar)), "off") {
		return true
	}
	mode, err := executil.ParseScopeMode(os.Getenv(executil.ScopeEnvVar))
	return err == nil && mode == executil.ScopeOff
}

func hasSystemdUserBus() bool {
	if addr := os.Getenv("DBUS_SESSION_BUS_ADDRESS"); addr != "" {
		if rest, ok := strings.CutPrefix(addr, "unix:path="); ok {
			p := rest
			if i := strings.IndexAny(p, ",;"); i >= 0 {
				p = p[:i]
			}
			if p == "" {
				return false
			}
			_, err := os.Stat(p)
			return err == nil
		}
		return true
	}
	if dir := os.Getenv("XDG_RUNTIME_DIR"); dir != "" {
		_, err := os.Stat(filepath.Join(dir, "bus"))
		return err == nil
	}
	return false
}

// followerServiceEnv forwards the launching process's tool paths, heavy
// lineage and peeragent overrides without binding the follower to a Claude
// session or parent peer job that may exit before this job finishes.
func followerServiceEnv(base []string) []string {
	env := heavy.LaunchEnvironment(base)
	keep := map[string]bool{
		"PATH":                  true,
		"HOME":                  true,
		"HEAVYD_DASHBOARD":      true,
		"HEAVY_PARENT_SESSIONS": true,
		"XDG_CONFIG_HOME":       true,
		"XDG_CACHE_HOME":        true,
		"XDG_STATE_HOME":        true,
		"CLAUDE_CONFIG_DIR":     true,
		"CODEX_HOME":            true,
	}
	var out []string
	for _, entry := range env {
		key, val, ok := strings.Cut(entry, "=")
		if !ok || val == "" {
			continue
		}
		if key == "PEERAGENT_JOB_ID" || key == "PEERAGENT_JOB_DIR" {
			continue
		}
		if keep[key] || strings.HasPrefix(key, "PEERAGENT_") {
			out = append(out, entry)
		}
	}
	return out
}

func (systemdFollowerManager) Environment() []string { return followerServiceEnv(os.Environ()) }

func (m systemdFollowerManager) Start(executable string, job jobs.Job) (string, error) {
	return m.startJob(ParkedFollower{JobID: job.ID, CWD: job.CWD, Executable: FollowerExecutable(os.Args[0], executable),
		LogPath: followerLog(job), Env: m.Environment()})
}

func (m systemdFollowerManager) StartParked(p ParkedFollower) error {
	unit, err := m.startJob(p)
	if err == nil && unit == "" {
		return errors.New("no systemd user manager")
	}
	return err
}

func (m systemdFollowerManager) startJob(p ParkedFollower) (string, error) {
	directory := p.CWD
	if info, err := os.Stat(directory); err != nil || !info.IsDir() {
		directory = "/" // The follower itself says what a removed folder means for its job.
	}
	return m.startService(FollowerUnitName(p.JobID), directory, "Peeragent follower for job "+p.JobID, p.LogPath, p.Env, []string{
		"Restart=on-failure",
		"RestartPreventExitStatus=4 200", // Refusal or missing working directory (CHDIR) needs the caller.
		"RestartForceExitStatus=SIGTERM SIGHUP SIGINT SIGPIPE",
	}, p.Executable, "--follow-job", p.JobID, "--cwd", p.CWD)
}

// EnsureShared starts the one service that waits for all parked followers. It
// carries no job's own settings: what it wakes runs with the job's own.
func (m systemdFollowerManager) EnsureShared(executable string) error {
	dir, err := parkedDir()
	if err != nil {
		return err
	}
	var env []string
	for _, entry := range m.Environment() {
		key, _, _ := strings.Cut(entry, "=")
		if !strings.HasPrefix(key, "PEERAGENT_") && key != "HEAVY_PARENT_SESSIONS" || key == "PEERAGENT_STATE_DIR" || strings.HasPrefix(key, "PEERAGENT_TEST_") {
			env = append(env, entry)
		}
	}
	unit, err := m.startService(sharedFollowerUnitName(), "/", "Peeragent followers of all waiting jobs", filepath.Join(dir, "shared.log"), env, []string{
		"Restart=always",
		"StartLimitIntervalSec=0",
	}, executable, "--follow-parked")
	if err == nil && unit == "" {
		return errors.New("no systemd user manager")
	}
	return err
}

func (m systemdFollowerManager) startService(unit, directory, about, logPath string, env, properties []string, command ...string) (string, error) {
	if followerServiceDisabled() || !hasSystemdUserBus() {
		return "", nil
	}
	runner, err := exec.LookPath("systemd-run")
	if err != nil {
		return "", nil
	}
	if _, err := exec.LookPath("systemctl"); err != nil {
		return "", nil
	}
	args := []string{
		"--user",
		"--unit=" + unit,
		"--slice=" + executil.WorkerSlice,
		"--collect",
		"--quiet",
		"--expand-environment=no",
		"--working-directory=" + directory,
		"--description=" + about,
	}
	for _, property := range append([]string{
		"Type=exec",
		"CollectMode=inactive-or-failed",
		"RestartSec=" + followRetryPause.String(),
		"OOMScoreAdjust=200",
		"StandardOutput=append:" + logPath,
		"StandardError=append:" + logPath,
	}, properties...) {
		args = append(args, "-p", property)
	}
	for _, entry := range env {
		args = append(args, "--setenv="+entry)
	}
	args = append(append(args, "--"), command...)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, runner, args...).CombinedOutput()
	if err != nil {
		if unitActive(context.Background(), unit) {
			return unit, nil
		}
		msg := strings.TrimSpace(string(out))
		if msg != "" {
			return "", fmt.Errorf("start follower service %s: %w: %s", unit, err, msg)
		}
		return "", fmt.Errorf("start follower service %s: %w", unit, err)
	}
	return unit, nil
}

// Active reads the parked follower's note before it asks systemd: a listener
// asks every two seconds, and nearly every job it listens to is parked.
func (systemdFollowerManager) Active(ctx context.Context, unit string) bool {
	if !isValidFollowerUnit(unit) || !hasSystemdUserBus() {
		return false
	}
	if parkedFollower(unit) {
		return sharedFollowerLives() || unitActive(ctx, sharedFollowerUnitName())
	}
	return unitActive(ctx, unit)
}

func unitActive(ctx context.Context, unit string) bool {
	control, err := exec.LookPath("systemctl")
	if err != nil {
		return false
	}
	tctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, _ := exec.CommandContext(tctx, control, "--user", "is-active", unit).Output()
	state := strings.TrimSpace(string(out))
	return state == "active" || state == "activating"
}
