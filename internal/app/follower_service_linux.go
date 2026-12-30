//go:build linux

package app

import (
	"context"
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

func (systemdFollowerManager) Start(executable string, job jobs.Job) (string, error) {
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
	unit := FollowerUnitName(job.ID)
	logPath := filepath.Join(filepath.Dir(job.LogPath), "follower.log")
	args := []string{
		"--user",
		"--unit=" + unit,
		"--slice=" + executil.WorkerSlice,
		"--collect",
		"--quiet",
		"--expand-environment=no",
		"--working-directory=" + job.CWD,
		"--description=Peeragent follower for job " + job.ID,
		"-p", "Type=exec",
		"-p", "CollectMode=inactive-or-failed",
		"-p", "Restart=on-failure",
		"-p", "RestartPreventExitStatus=4 200", // Refusal or missing working directory (CHDIR) needs the caller.
		"-p", "RestartForceExitStatus=SIGTERM SIGHUP SIGINT SIGPIPE",
		"-p", "RestartSec=" + followRetryPause.String(),
		"-p", "OOMScoreAdjust=200",
		"-p", "StandardOutput=append:" + logPath,
		"-p", "StandardError=append:" + logPath,
	}
	for _, entry := range followerServiceEnv(os.Environ()) {
		args = append(args, "--setenv="+entry)
	}
	launchExe := FollowerExecutable(os.Args[0], executable)
	args = append(args, "--", launchExe, "--follow-job", job.ID, "--cwd", job.CWD)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, runner, args...).CombinedOutput()
	if err != nil {
		if (systemdFollowerManager{}).Active(context.Background(), unit) {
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

func (systemdFollowerManager) Active(ctx context.Context, unit string) bool {
	if !isValidFollowerUnit(unit) || !hasSystemdUserBus() {
		return false
	}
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
