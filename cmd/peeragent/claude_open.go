package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/nklisch/peeragent/internal/accountpool"
	"github.com/nklisch/peeragent/internal/browserprofile"
	"github.com/nklisch/peeragent/internal/claudepool"
	"github.com/nklisch/peeragent/internal/input"
	"github.com/nklisch/peeragent/internal/termtext"
)

// quickHandoffWindow detects when Chromium immediately hands off to an already
// running browser process for the same --user-data-dir and exits right away.
const quickHandoffWindow = 2 * time.Second

func inputIsTerminal(in io.Reader) bool {
	f, ok := in.(*os.File)
	return ok && termtext.IsTerminal(f)
}

func formatAccountHeading(target claudepool.OpenTarget) string {
	if target.Identity != "" && target.Identity != target.Name {
		return fmt.Sprintf("%s (%s)", target.Name, target.Identity)
	}
	return target.Name
}

func formatExpectedSignIn(target claudepool.OpenTarget) string {
	if target.Identity != "" {
		return target.Identity
	}
	return target.Name
}

func formatResetChoiceLine(choice claudepool.ResetChoice, info claudepool.SavedReset, now time.Time) string {
	var parts []string
	switch choice.Advice {
	case claudepool.ResetNow:
		parts = append(parts, "Use now")
	case claudepool.ResetWait:
		parts = append(parts, "Can wait")
	default:
		parts = append(parts, "Check usage first")
	}
	if choice.Advice != claudepool.ResetUnknown {
		win := choice.Window
		if win != "" && win != "weekly" {
			win = accountpool.WindowName(win) + " "
		} else {
			win = ""
		}
		usage := fmt.Sprintf("%s%d%% used", win, choice.Used)
		if !choice.RefillsAt.IsZero() {
			usage += ", refills " + when(choice.RefillsAt, now)
		}
		parts = append(parts, usage)
	}
	title := info.Label
	if title == "" {
		title = "Saved reset"
	}
	if info.Left > 1 {
		title = fmt.Sprintf("%dx %s", info.Left, title)
	}
	if !info.ExpiresAt.IsZero() {
		parts = append(parts, title+" expires "+when(info.ExpiresAt, now))
	} else {
		parts = append(parts, title+" (expiry not reported)")
	}
	return strings.Join(parts, " · ")
}

func claudeOpen(ctx context.Context, in io.Reader, out io.Writer, s claudepool.Store, p *input.PoolRequest, opts claudepool.OpenOptions) error {
	if !p.WithResets {
		return claudeOpenOne(out, s, p.Name, opts)
	}
	return claudeOpenWithResets(ctx, in, out, s, opts)
}

func claudeOpenOne(out io.Writer, s claudepool.Store, name string, opts claudepool.OpenOptions) error {
	target, proc, err := s.OpenAccount(name, opts)
	if err != nil {
		return err
	}
	proc.Detach()
	who := formatExpectedSignIn(target)
	fmt.Fprintf(out, "Opened claude.ai for %s.\n", formatAccountHeading(target))
	fmt.Fprintf(out, "  Window: %s\n", target.WindowName)
	if len(target.SameAs) > 0 {
		fmt.Fprintf(out, "  Same Claude account as %s (shared browser profile).\n", strings.Join(target.SameAs, ", "))
	}
	if target.ProfileCreated {
		fmt.Fprintf(out, "  First time for this profile: sign in as %s yourself. After that it stays signed in.\n", who)
	} else {
		fmt.Fprintf(out, "  Saved browser profile (sign in as %s if asked).\n", who)
	}
	fmt.Fprintln(out, "  peeragent prefills nothing and reads nothing from the browser.")
	return nil
}

func claudeOpenWithResets(ctx context.Context, in io.Reader, out io.Writer, s claudepool.Store, opts claudepool.OpenOptions) error {
	now := time.Now().UTC()
	targets, unchecked, err := s.ResetOpenPlan(now)
	if err != nil {
		return err
	}
	if len(targets) == 0 {
		fmt.Fprintln(out, "No Claude accounts have saved resets noted right now.")
		if len(unchecked) > 0 {
			fmt.Fprintf(out, "Saved resets have not been checked yet for: %s.\n", strings.Join(unchecked, ", "))
		}
		return nil
	}
	browser := opts.Browser
	if browser == "" {
		browser, err = browserprofile.FindBrowser()
		if err != nil {
			return err
		}
		opts.Browser = browser
	}
	fmt.Fprintf(out, "Opening %d Claude account(s) with saved resets, in suggested order.\n", len(targets))
	if len(unchecked) > 0 {
		fmt.Fprintf(out, "Not counted (saved resets not checked yet): %s.\n", strings.Join(unchecked, ", "))
	}
	fmt.Fprintln(out, "peeragent prefills nothing and reads nothing from the browser.")

	interactive := inputIsTerminal(in)
	lines := make(chan string, 1)
	eof := make(chan struct{})
	if in != nil {
		go func() {
			defer close(eof)
			scanner := bufio.NewScanner(in)
			for scanner.Scan() {
				select {
				case lines <- strings.TrimSpace(scanner.Text()):
				case <-ctx.Done():
					return
				}
			}
		}()
	} else {
		close(eof)
	}

	opened := 0
	for i, target := range targets {
		fmt.Fprintf(out, "\n[%d/%d] %s\n", i+1, len(targets), formatAccountHeading(target))
		if len(target.SameAs) > 0 {
			fmt.Fprintf(out, "  Also listed as: %s (counted once).\n", strings.Join(target.SameAs, ", "))
		}
		for j, choice := range target.Resets {
			var info claudepool.SavedReset
			if j < len(target.ResetInfo) {
				info = target.ResetInfo[j]
			}
			fmt.Fprintf(out, "  %s\n", formatResetChoiceLine(choice, info, now))
		}
		fmt.Fprintf(out, "  Window: %s\n", target.WindowName)
		fmt.Fprintf(out, "  Sign in as %s if asked.\n", formatExpectedSignIn(target))

		started := time.Now()
		launched, proc, err := claudepool.OpenPreparedTarget(target, opts)
		if err != nil {
			return err
		}
		opened++
		if launched.ProfileCreated {
			fmt.Fprintln(out, "  First time for this profile: your sign-in will stay saved for next time.")
		}
		waitDone := make(chan error, 1)
		go func() { waitDone <- proc.Wait() }()

		hasMore := i+1 < len(targets)
		if hasMore {
			fmt.Fprintln(out, "  Close the window or press Enter for the next account (q to stop)...")
		} else {
			fmt.Fprintln(out, "  Last account. Close the window or press Enter to finish...")
		}

		stop := false
		select {
		case <-ctx.Done():
			fmt.Fprintln(out, "\nStopped.")
			return nil
		case line := <-lines:
			if strings.EqualFold(line, "q") || strings.EqualFold(line, "quit") {
				stop = true
			}
		case waitErr := <-waitDone:
			if interactive && waitErr == nil && time.Since(started) < quickHandoffWindow && hasMore {
				fmt.Fprintln(out, "  Opened in an existing browser window. Press Enter for the next account (q to stop)...")
				select {
				case <-ctx.Done():
					fmt.Fprintln(out, "\nStopped.")
					return nil
				case line := <-lines:
					if strings.EqualFold(line, "q") || strings.EqualFold(line, "quit") {
						stop = true
					}
				case <-eof:
				}
			}
		}
		if stop {
			fmt.Fprintf(out, "Stopped after %d of %d account(s).\n", opened, len(targets))
			return nil
		}
	}
	fmt.Fprintf(out, "\nDone (%d account(s) opened).\n", opened)
	return nil
}
