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
	"syscall"
	"time"

	"github.com/nklisch/peeragent/internal/claudepool"
	"github.com/nklisch/peeragent/internal/input"
	"github.com/nklisch/peeragent/internal/jobs"
)

const gatewayUnit = "peeragent-claude-gateway.service"

func claudeCommand(ctx context.Context, out io.Writer, s claudepool.Store, p *input.PoolRequest) error {
	switch p.Command {
	case "status":
		return claudeStatus(out, s, p.JSON)
	case "check":
		view, err := s.Snapshot(time.Now().UTC())
		if err != nil || !view.Gateway {
			return errors.New("Claude gateway is offline")
		}
		for _, a := range view.Accounts {
			if !a.Enabled {
				continue
			}
			if a.SignIn != "signed_in" {
				return errors.New("an enabled Claude account needs sign-in")
			}
			q := a.Groups[0].Quota
			if q == nil || q.Stale || len(q.Windows) == 0 {
				return errors.New("waiting for fresh usage from Claude Code")
			}
		}
		if view.Routes["opus"] == "" {
			return errors.New("no automatic account can serve Opus")
		}
		fmt.Fprintln(out, "Claude gateway is running with fresh usage and an available Opus route.")
		return nil
	case "install-service":
		return installGateway(out, s, p.DryRun)
	case "serve":
		ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
		defer stop()
		return s.Serve(ctx)
	case "import":
		return s.Import(ctx)
	case "rollback":
		if runtime.GOOS != "linux" {
			return errors.New("rollback requires a Linux user service")
		}
		if exec.CommandContext(ctx, "systemctl", "--user", "disable", "--now", gatewayUnit).Run() != nil {
			return errors.New("could not stop the peeragent gateway")
		}
		if err := s.Restore(ctx); err != nil {
			return err
		}
		if exec.CommandContext(ctx, "systemctl", "--user", "enable", "--now", "claude-unlimited.service").Run() != nil {
			return errors.New("logins restored, but claude-unlimited.service did not start")
		}
		return nil
	}
	return errors.New("unknown Claude pool command")
}

// Installing never enables or starts the gateway. Use the stable launcher
// so the next service start follows a deployment without editing the unit.
func installGateway(out io.Writer, s claudepool.Store, dryRun bool) error {
	if runtime.GOOS != "linux" {
		return errors.New("the Claude gateway requires Linux")
	}
	dir, err := userUnitDir()
	if err != nil {
		return err
	}
	unit := fmt.Sprintf(`[Unit]
Description=peeragent Claude Messages gateway
After=default.target

[Service]
ExecStart=%%h/.local/bin/peeragent claude-pool serve
Environment="PATH=%%h/.local/bin:/usr/local/bin:/usr/bin:/bin"
Environment=%s
UMask=0077
LimitCORE=0
Restart=on-failure
RestartSec=5

[Install]
WantedBy=default.target
`, systemdQuote("PEERAGENT_CLAUDE_POOL_DIR="+s.Root))
	if dryRun {
		fmt.Fprint(out, unit)
		return nil
	}
	if os.MkdirAll(dir, 0755) != nil || jobs.AtomicWriteFile(filepath.Join(dir, gatewayUnit), []byte(unit), 0644) != nil {
		return errors.New("could not install the Claude gateway unit")
	}
	fmt.Fprintln(out, "Installed the Claude gateway unit. Activation is a separate cutover step.")
	return nil
}
