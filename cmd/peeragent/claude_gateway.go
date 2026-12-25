package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/nklisch/peeragent/internal/claudepool"
	"github.com/nklisch/peeragent/internal/codexpool"
	"github.com/nklisch/peeragent/internal/input"
	"github.com/nklisch/peeragent/internal/jobs"
)

const (
	gatewayUnit   = "peeragent-claude-gateway.service"
	gatewaySocket = "peeragent-claude-gateway.socket"
)

func serveGateway(ctx context.Context, serve func(context.Context) error) error {
	// Keep the gateway available even if the Codex pool cannot be located.
	store, err := codexpool.Open()
	if err != nil {
		log.Print("could not locate the Codex pool for scheduled resets")
	} else {
		stop := store.StartResetSchedule(ctx, nil)
		defer stop()
	}
	return serve(ctx)
}

func claudeCommand(ctx context.Context, out io.Writer, s claudepool.Store, p *input.PoolRequest) error {
	switch p.Command {
	case "status":
		return claudeStatus(out, s, p.JSON)
	case "open":
		ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
		defer stop()
		return claudeOpen(ctx, os.Stdin, out, s, p, claudepool.OpenOptions{})
	case "renewal":
		return claudeRenewalCommand(out, s, p, time.Now())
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
	case "compression":
		on := p.Name == "on"
		if err := s.SetCompress(on); err != nil {
			return err
		}
		if on {
			fmt.Fprintln(out, "The Claude gateway compresses large requests to Anthropic from the next one on.")
		} else {
			fmt.Fprintln(out, "The Claude gateway sends every request uncompressed from the next one on.")
		}
		return nil
	case "install-service":
		return installGateway(out, s, p.DryRun)
	case "serve":
		ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
		defer stop()
		return serveGateway(ctx, s.Serve)
	case "import":
		return s.Import(ctx)
	case "rollback":
		if runtime.GOOS != "linux" {
			return errors.New("rollback requires a Linux user service")
		}
		units := []string{"--user", "disable", "--now", gatewayUnit}
		if dir, err := userUnitDir(); err == nil {
			if _, err := os.Stat(filepath.Join(dir, gatewaySocket)); err == nil {
				units = append(units, gatewaySocket)
			}
		}
		if exec.CommandContext(ctx, "systemctl", units...).Run() != nil {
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
TimeoutStopSec=%d

[Install]
WantedBy=default.target
`, systemdQuote("PEERAGENT_CLAUDE_POOL_DIR="+s.Root), int((claudepool.DrainLimit + 30*time.Second).Seconds()))
	// systemd holds the socket, so requests wait through a restart.
	socket := fmt.Sprintf(`[Unit]
Description=Socket of the peeragent Claude Messages gateway

[Socket]
ListenStream=%s
Backlog=4096

[Install]
WantedBy=sockets.target
`, claudepool.Address)
	if dryRun {
		fmt.Fprint(out, unit+"\n"+socket)
		return nil
	}
	if os.MkdirAll(dir, 0755) != nil || jobs.AtomicWriteFile(filepath.Join(dir, gatewayUnit), []byte(unit), 0644) != nil ||
		jobs.AtomicWriteFile(filepath.Join(dir, gatewaySocket), []byte(socket), 0644) != nil {
		return errors.New("could not install the Claude gateway unit")
	}
	fmt.Fprintln(out, "Installed the Claude gateway unit and its socket. Activation is a separate cutover step.")
	return nil
}

func claudeRenewalCommand(out io.Writer, s claudepool.Store, p *input.PoolRequest, now time.Time) error {
	today := claudepool.LocalCalendarDate(now)
	switch p.RenewalAction {
	case "set":
		saved, err := s.SetRenewal(p.Name, claudepool.RenewalEntry{
			Date:    p.RenewalDate,
			Event:   p.RenewalEvent,
			Cadence: p.RenewalCadence,
			Checked: today.String(),
		})
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "Saved %s: %s %s (%s, checked %s).\n", p.Name, saved.Event, saved.Date, saved.Cadence, saved.Checked)
		return nil
	case "remove":
		if err := s.RemoveRenewal(p.Name); err != nil {
			return err
		}
		fmt.Fprintf(out, "Removed renewal date for %s.\n", p.Name)
		return nil
	case "list", "":
		evaluated, err := s.EvaluateRenewalsAt(today)
		if err != nil {
			return err
		}
		rows := make([]claudepool.RenewalView, 0, len(evaluated))
		for label, v := range evaluated {
			v.Label = label
			rows = append(rows, v)
		}
		claudepool.SortRenewalViews(rows)
		if p.JSON {
			enc := json.NewEncoder(out)
			enc.SetIndent("", "  ")
			return enc.Encode(rows)
		}
		if len(rows) == 0 {
			fmt.Fprintln(out, "No Claude renewal dates recorded. Add one with `peeragent claude-pool renewal set LABEL YYYY-MM-DD --renews|--ends [--monthly|--annual]`.")
			return nil
		}
		tw := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
		for _, r := range rows {
			var tags []string
			if r.DueSoon {
				tags = append(tags, "due soon")
			}
			if r.Estimated {
				tags = append(tags, "estimated")
			}
			if r.Cadence != "" && r.Cadence != claudepool.RenewalCadenceUnknown {
				tags = append(tags, r.Cadence)
			}
			if r.Checked != "" {
				tags = append(tags, "checked "+r.Checked)
			}
			meta := ""
			if len(tags) > 0 {
				meta = "(" + strings.Join(tags, ", ") + ")"
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\n", r.Label, claudepool.FormatRenewalSummary(r), meta)
		}
		return tw.Flush()
	default:
		return fmt.Errorf("unknown claude-pool renewal action %q", p.RenewalAction)
	}
}
