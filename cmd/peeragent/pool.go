package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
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
	case "help":
		fmt.Fprintln(out, input.PoolUsage)
		return nil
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
		return reportProbe(out, store, pool.Name, outcome)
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

// signInTries is how many links one `agy-pool add` or `login` offers when
// Google refuses a code.
const signInTries = 3

// terminalSignIn relays a sign-in through the terminal: Google's link
// printed (and opened when a desktop is there), the code pasted on standard
// input. who says whose Google account to sign in with.
func terminalSignIn(out io.Writer, who string, noBrowser bool) agypool.SignInIO {
	return agypool.SignInIO{
		Code:   os.Stdin,
		Output: out,
		OnLink: func(link string) {
			if !noBrowser && browserAvailable() && openBrowser(link) == nil {
				fmt.Fprintln(out, "Opening Google's sign-in in your browser (link below if it doesn't open).")
			} else {
				fmt.Fprintln(out, "Open Google's sign-in in your browser:")
			}
			fmt.Fprintf(out, "\n  %s\n\n", link)
			fmt.Fprintf(out, "Sign in with %s, then paste the code (or the whole address of the page you land on) here and press Enter.\n", who)
		},
	}
}

// withRetries runs a sign-in, and again with a fresh link when Google
// refuses the code, up to signInTries links in all.
func withRetries[T any](out io.Writer, signIn func() (T, error)) (T, error) {
	for try := 1; ; try++ {
		result, err := signIn()
		if err == nil || !errors.Is(err, gemini.ErrCodeRefused) || try == signInTries {
			return result, err
		}
		fmt.Fprintf(out, "\n%s.\nHere is a fresh link (%d of %d); paste its code soon after Google shows it.\n\n", gemini.ErrCodeRefused, try+1, signInTries)
	}
}

// poolAdd signs a new account in, then names it: by NAME when one is given,
// else by the email agy says it signed in as.
func poolAdd(ctx context.Context, out io.Writer, store agypool.Store, pool *input.PoolRequest) error {
	who := "the Google account to add"
	if pool.Name != "" {
		who = "the Google account to add as " + pool.Name
	}
	fmt.Fprintln(out, "Adding an Antigravity account.")
	res, err := withRetries(out, func() (agypool.SignInResult, error) {
		return store.Add(ctx, terminalSignIn(out, who, pool.NoBrowser), agypool.AddOptions{
			Name: pool.Name, Priority: pool.Priority, PrioritySet: pool.PrioritySet, Manual: pool.Manual,
		})
	})
	if err != nil {
		return err
	}
	if res.Existing != "" {
		fmt.Fprintf(out, "\nThat Google account is already in the pool as %s; nothing changed.\n", res.Existing)
		return nil
	}
	if problem := agypool.ProbeError(res.Name, res.Outcome); problem != nil {
		fmt.Fprintf(out, "\nAdded %s, but the test after its sign-in did not pass.\n", res.Name)
		return problem
	}
	fmt.Fprintf(out, "\nAdded %s: signed in and working.\n", res.Name)
	if pool.Name == "" && !res.FromEmail {
		fmt.Fprintf(out, "agy did not say which Google account this is, so it is named %s. Give a name with `peeragent agy-pool add NAME` next time.\n", res.Name)
	}
	printGroups(out, store, res.Name)
	return nil
}

// poolSignIn signs an account of the pool in again and tests it.
func poolSignIn(ctx context.Context, out io.Writer, store agypool.Store, name string, noBrowser bool) error {
	fmt.Fprintf(out, "Signing %s in again.\n", name)
	res, err := withRetries(out, func() (agypool.SignInResult, error) {
		return store.SignIn(ctx, name, terminalSignIn(out, name+"'s Google account", noBrowser))
	})
	if err != nil {
		return err
	}
	if res.Twin != "" {
		fmt.Fprintf(out, "\nNote: %s is now the same Google account as %s.\n", name, res.Twin)
	}
	if problem := agypool.ProbeError(name, res.Outcome); problem != nil {
		fmt.Fprintf(out, "\n%s is signed in, but the test after it did not pass.\n", name)
		return problem
	}
	fmt.Fprintf(out, "\n%s: signed in and working.\n", name)
	printGroups(out, store, name)
	return nil
}

// printGroups prints an account's quota groups as status shows them.
func printGroups(out io.Writer, store agypool.Store, name string) {
	status, err := store.Snapshot(time.Now().UTC())
	if err != nil {
		return
	}
	table := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	for _, account := range status.Accounts {
		if account.Name == name {
			for _, group := range account.Groups {
				fmt.Fprintf(table, "  %s\t%s\n", capitalized(agypool.GroupLabel(group.Group)), groupState(account, group, status.Now))
				for _, line := range quotaLines(group, status) {
					fmt.Fprintf(table, "  \t%s\n", line)
				}
			}
		}
	}
	_ = table.Flush()
}

func reportProbe(out io.Writer, store agypool.Store, name string, outcome gemini.Outcome) error {
	if err := agypool.ProbeError(name, outcome); err != nil {
		return err
	}
	fmt.Fprintln(out, store.TestedLine(name))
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
	defer pageAddress(out)
	if len(status.Accounts) == 0 {
		fmt.Fprintf(out, "The account pool (%s) has no accounts: Gemini jobs run on agy's own sign-in.\nAdd one with `peeragent agy-pool add`.\n", store.Root)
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
			fmt.Fprintf(table, "  %s\t%s\n", capitalized(agypool.GroupLabel(group.Group)), groupState(account, group, status.Now))
			for _, line := range quotaLines(group, status) {
				fmt.Fprintf(table, "  \t%s\n", line)
			}
		}
		if account.BankedResets > 0 {
			fmt.Fprintf(table, "  \t%d banked reset(s) you can claim in the desktop app\n", account.BankedResets)
		}
		for _, job := range account.Running {
			fmt.Fprintf(table, "  running\t%s %s (%s)\n", job.JobID, job.Model, job.CWD)
		}
	}
	err = table.Flush()
	fmt.Fprintln(out)
	return err
}

// pageAddress says where the accounts page is, or how to start it.
func pageAddress(out io.Writer) {
	address := fmt.Sprintf("http://127.0.0.1:%d/", input.DefaultPagePort)
	client := http.Client{Timeout: 500 * time.Millisecond}
	if response, err := client.Get(address); err == nil {
		_ = response.Body.Close()
		fmt.Fprintf(out, "Accounts page: %s\n", address)
		return
	}
	fmt.Fprintf(out, "Accounts page: not running; start it with `peeragent agy-pool serve`, or keep it running with `peeragent agy-pool install-service`.\n")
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

// quotaLines are agy's reading of a group's limits: "Weekly 30% left,
// resets 2026-12-09 04:22 (in 6d 6h)", one a limit, and how old the reading is.
func quotaLines(group agypool.AccountGroupStatus, status agypool.Status) []string {
	q := group.Quota
	if !status.QuotaReadable || q == nil {
		return nil
	}
	var lines []string
	for _, w := range q.Windows {
		line := fmt.Sprintf("%s %d%% left", agypool.WindowName(w.Window), int(w.Fraction*100))
		switch {
		case w.Fraction >= 1 || w.ResetAt.IsZero():
			line += ", " + agypool.NotStarted
		default:
			line += ", resets " + when(w.ResetAt, status.Now)
		}
		lines = append(lines, line)
	}
	read := "read just now"
	if age := status.Now.Sub(q.ReadAt).Round(time.Minute); age >= time.Minute {
		read = "read " + shortDuration(age) + " ago"
	}
	if q.Stale {
		read += " (too old to move jobs; it only orders them)"
	}
	return append(lines, read)
}

// groupState is one quota group of an account as status shows it.
func groupState(account agypool.AccountStatus, group agypool.AccountGroupStatus, now time.Time) string {
	state := group.State
	switch group.State {
	case "spent":
		state = "spent until " + when(group.HeldUntil, now)
		if group.Stop != "" {
			state += ": " + group.Stop
		}
	case "cooling":
		state = "cooling until " + when(account.CooldownUntil, now)
		if account.CooldownReason != "" {
			state += ": " + account.CooldownReason
		}
	case "needs_sign_in", "needs_verification":
		state = "waiting for sign-in"
	}
	if group.Active {
		state += " (active)"
	}
	if !group.NextReset.IsZero() && group.State != "spent" && (group.Quota == nil || group.Quota.Stale) {
		state += "; next known reset " + when(group.NextReset, now)
	}
	return state
}
