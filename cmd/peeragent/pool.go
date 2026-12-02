package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/nklisch/peeragent/internal/agypool"
	"github.com/nklisch/peeragent/internal/gemini"
	"github.com/nklisch/peeragent/internal/input"
)

// runPoolCommand runs `peeragent agy-pool ...`: the Antigravity accounts that
// Gemini jobs rotate across.
func runPoolCommand(ctx context.Context, pool *input.PoolRequest) error {
	store, err := agypool.Open()
	if err != nil {
		return err
	}
	out := os.Stdout
	switch pool.Command {
	case "status":
		return poolStatus(out, store, pool.JSON)
	case "add":
		return poolAdd(ctx, out, store, pool)
	case "login":
		return poolSignIn(ctx, out, store, pool.Name, pool.NoBrowser)
	case "test":
		outcome, err := store.Test(ctx, pool.Name)
		if err != nil {
			return err
		}
		return reportProbe(out, pool.Name, outcome)
	case "enable", "disable":
		said, err := store.SetEnabled(pool.Name, pool.Command == "enable")
		return say(out, said, err)
	case "priority":
		said, err := store.SetPriority(pool.Name, pool.Priority)
		return say(out, said, err)
	case "remove":
		return poolRemove(out, store, pool.Name, pool.Yes)
	case "serve":
		return poolServe(ctx, out, store, pool)
	case "install-service":
		return poolInstallService(out, store, pool)
	}
	return fmt.Errorf("unknown agy-pool command %q", pool.Command)
}

func say(out io.Writer, said string, err error) error {
	if err == nil {
		fmt.Fprintln(out, said+".")
	}
	return err
}

// terminalSignIn relays a sign-in through the terminal: Google's link
// printed (and opened), the code typed on standard input.
func terminalSignIn(out io.Writer, who string, noBrowser bool) agypool.SignInIO {
	fmt.Fprintf(out, "Starting Antigravity's sign-in for %s.\n", who)
	return agypool.SignInIO{
		Code:   os.Stdin,
		Output: out,
		OnLink: func(link string) {
			fmt.Fprintf(out, "\npeeragent: sign %s in at this link: %s\n", who, link)
			if !noBrowser && browserAvailable() && openBrowser(link) == nil {
				fmt.Fprintln(out, "peeragent: opened it in your browser.")
			}
			fmt.Fprintln(out, "peeragent: sign in with the Google account you want, then paste the code the page shows here and press Enter.")
			fmt.Fprintln(out)
		},
	}
}

// poolAdd signs a new account in, then names it: by NAME when one is given,
// else by the email agy says it signed in as.
func poolAdd(ctx context.Context, out io.Writer, store agypool.Store, pool *input.PoolRequest) error {
	who := pool.Name
	if who == "" {
		who = "the new account"
	}
	res, err := store.Add(ctx, terminalSignIn(out, who, pool.NoBrowser), agypool.AddOptions{
		Name: pool.Name, Priority: pool.Priority, PrioritySet: pool.PrioritySet, Manual: pool.Manual,
	})
	if err != nil {
		return err
	}
	if res.Existing != "" {
		fmt.Fprintf(out, "\nThat Google account is already in the pool as %s; nothing changed.\n", res.Existing)
		return nil
	}
	switch {
	case pool.Name != "":
		fmt.Fprintf(out, "\nAdded %s to the account pool (%s).\n", res.Name, store.AccountDir(res.Name))
	case res.FromEmail:
		fmt.Fprintf(out, "\nAdded %s to the account pool, named after its email (%s).\n", res.Name, store.AccountDir(res.Name))
	default:
		fmt.Fprintf(out, "\nagy did not say which Google account this is, so it is named %s (%s). Give a name with `peeragent agy-pool add NAME` next time.\n", res.Name, store.AccountDir(res.Name))
	}
	return reportProbe(out, res.Name, res.Outcome)
}

// poolSignIn signs an account of the pool in again and tests it.
func poolSignIn(ctx context.Context, out io.Writer, store agypool.Store, name string, noBrowser bool) error {
	res, err := store.SignIn(ctx, name, terminalSignIn(out, name, noBrowser))
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "\n%s is signed in.\n", name)
	if res.Twin != "" {
		fmt.Fprintf(out, "Note: %s is now the same Google account as %s.\n", name, res.Twin)
	}
	return reportProbe(out, name, res.Outcome)
}

func reportProbe(out io.Writer, name string, outcome gemini.Outcome) error {
	if err := agypool.ProbeError(name, outcome); err != nil {
		return err
	}
	fmt.Fprintf(out, "%s works: agy opened a session on it.\n", name)
	return nil
}

func poolRemove(out io.Writer, store agypool.Store, name string, yes bool) error {
	if !yes {
		return fmt.Errorf("removing %s deletes its folder (%s) with its sign-in and every conversation in it; run `peeragent agy-pool remove %s --yes` to go ahead", name, store.AccountDir(name), name)
	}
	if err := store.Remove(name); err != nil {
		return err
	}
	fmt.Fprintf(out, "Removed %s and deleted its folder.\n", name)
	return nil
}

func poolStatus(out io.Writer, store agypool.Store, asJSON bool) error {
	status, err := store.Snapshot(time.Now().UTC())
	if err != nil {
		return err
	}
	if asJSON {
		encoder := json.NewEncoder(out)
		encoder.SetIndent("", "  ")
		return encoder.Encode(status)
	}
	if len(status.Accounts) == 0 {
		fmt.Fprintf(out, "The account pool (%s) has no accounts: Gemini jobs run on agy's own sign-in.\nAdd one with `peeragent agy-pool add NAME`.\n", store.Root)
		return nil
	}
	fmt.Fprintf(out, "Account pool: %s\n\n", store.Root)
	for _, group := range status.Groups {
		line := fmt.Sprintf("%s: %d ready, %d spent, %d cooling, %d need sign-in", capitalized(group.Label), group.Ready, group.Spent, group.Cooling, group.SignIn)
		if group.Active != "" {
			line += "; active " + group.Active
		}
		if !group.FirstBack.IsZero() {
			line += "; first back " + when(group.FirstBack, status.Now)
		}
		fmt.Fprintln(out, line)
	}
	fmt.Fprintln(out)
	table := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	for _, account := range status.Accounts {
		flags := []string{fmt.Sprintf("priority %d", account.Priority)}
		if !account.Enabled {
			flags = append(flags, "disabled")
		}
		if !account.Automatic {
			flags = append(flags, "manual (only with --account)")
		}
		switch account.SignIn {
		case "needs_sign_in":
			flags = append(flags, "needs sign-in: peeragent agy-pool login "+account.Name)
		case "needs_verification":
			step := "Google asks to verify it"
			if account.VerificationURL != "" {
				step += " at " + account.VerificationURL
			}
			flags = append(flags, step+", then peeragent agy-pool login "+account.Name)
		default:
			flags = append(flags, "signed in")
		}
		if !account.LastUsedAt.IsZero() {
			flags = append(flags, "last used "+when(account.LastUsedAt, status.Now))
		}
		fmt.Fprintf(table, "%s\t%s\n", account.Name, strings.Join(flags, ", "))
		for _, group := range account.Groups {
			state := group.State
			switch group.State {
			case "spent":
				state = "spent until " + when(group.HeldUntil, status.Now)
				if group.Stop != "" {
					state += ": " + group.Stop
				}
			case "cooling":
				state = "cooling until " + when(account.CooldownUntil, status.Now)
				if account.CooldownReason != "" {
					state += ": " + account.CooldownReason
				}
			case "needs_sign_in", "needs_verification":
				state = "waiting for sign-in"
			}
			if group.Active {
				state += " (active)"
			}
			if !group.NextReset.IsZero() && group.State != "spent" {
				state += "; next known reset " + when(group.NextReset, status.Now)
			}
			fmt.Fprintf(table, "  %s\t%s\n", capitalized(agypool.GroupLabel(group.Group)), state)
		}
		for _, job := range account.Running {
			fmt.Fprintf(table, "  running\t%s %s (%s)\n", job.JobID, job.Model, job.CWD)
		}
	}
	return table.Flush()
}

func capitalized(text string) string {
	if text == "" {
		return text
	}
	return strings.ToUpper(text[:1]) + text[1:]
}

// when is a time in local time with how far off it is.
func when(at, now time.Time) string {
	local := at.Local().Format("2006-01-02 15:04")
	d := at.Sub(now).Round(time.Minute)
	switch {
	case d > 0:
		return fmt.Sprintf("%s (in %s)", local, shortDuration(d))
	case d < 0:
		return fmt.Sprintf("%s (%s ago)", local, shortDuration(-d))
	}
	return local + " (now)"
}

func shortDuration(d time.Duration) string {
	days := d / (24 * time.Hour)
	d -= days * 24 * time.Hour
	if days > 0 {
		return fmt.Sprintf("%dd%dh", days, d/time.Hour)
	}
	return strings.TrimSuffix(d.String(), "0s")
}

func browserAvailable() bool {
	if runtime.GOOS == "linux" || runtime.GOOS == "freebsd" || runtime.GOOS == "openbsd" {
		return os.Getenv("DISPLAY") != "" || os.Getenv("WAYLAND_DISPLAY") != ""
	}
	return true
}

func openBrowser(link string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", link)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", link)
	default:
		cmd = exec.Command("xdg-open", link)
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { _ = cmd.Wait() }()
	return nil
}
