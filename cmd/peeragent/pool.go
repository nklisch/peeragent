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

	"github.com/nklisch/peeragent/internal/accountpool"
	"github.com/nklisch/peeragent/internal/agypool"
	"github.com/nklisch/peeragent/internal/claudepool"
	"github.com/nklisch/peeragent/internal/codexpool"
	"github.com/nklisch/peeragent/internal/gemini"
	"github.com/nklisch/peeragent/internal/input"
	"github.com/nklisch/peeragent/internal/termtext"
)

// runPoolCommand runs `peeragent agy-pool ...` or `peeragent codex-pool ...`.
func runPoolCommand(ctx context.Context, pool *input.PoolRequest) error {
	if pool.Provider == "claude" {
		if pool.Command == "help" {
			fmt.Fprintln(os.Stdout, input.ClaudePoolUsage)
			return nil
		}
		store, err := claudepool.Open()
		if err != nil {
			return err
		}
		return claudeCommand(ctx, os.Stdout, store, pool)
	}
	if pool.Provider == "codex" {
		return runCodexPoolCommand(ctx, pool)
	}
	return runAgyPoolCommand(ctx, pool)
}

func runAgyPoolCommand(ctx context.Context, pool *input.PoolRequest) error {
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
	case "plan":
		return poolPlan(out, store, pool.JSON, pool.Compare)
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

func runCodexPoolCommand(ctx context.Context, pool *input.PoolRequest) error {
	store, err := codexpool.Open()
	if err != nil {
		return err
	}
	out := os.Stdout
	switch pool.Command {
	case "help":
		fmt.Fprintln(out, input.CodexPoolUsage)
		return nil
	case "status":
		return renderPoolStatus(out, codexpool.Spec, store.Root, func(now time.Time) (accountpool.Status, error) {
			return store.Snapshot(now)
		}, pool.JSON)
	case "plan":
		_, _ = store.EnsureAdopted()
		return renderPoolPlan(out, codexpool.Spec, store.Root, store.LoadReadOnly, pool.JSON, pool.Compare)
	case "add":
		return codexPoolAdd(ctx, out, store, pool)
	case "login":
		return codexPoolSignIn(ctx, out, store, pool.Name, pool.NoBrowser || pool.DeviceAuth)
	case "refresh":
		if _, err := store.EnsureAdopted(); err != nil {
			return err
		}
		names := []string{pool.Name}
		if pool.Name == "" {
			cfg, _, err := store.Load()
			if err != nil {
				return err
			}
			names = nil
			for _, a := range cfg.Accounts {
				names = append(names, a.Name)
			}
		}
		var failures []error
		for _, name := range names {
			if err := store.Refresh(ctx, name); err != nil {
				failures = append(failures, err)
				continue
			}
			fmt.Fprintln(out, "Refreshed", name)
		}
		return errors.Join(failures...)
	case "test":
		outcome, err := store.Test(ctx, pool.Name)
		if err != nil {
			return err
		}
		return reportCodexProbe(out, store, pool.Name, outcome)
	case "enable", "disable":
		said, err := store.SetEnabled(pool.Name, pool.Command == "enable")
		return say(out, said, err)
	case "priority":
		said, err := store.SetPriority(pool.Name, pool.Priority)
		return say(out, said, err)
	case "remove":
		return codexPoolRemove(out, store, pool.Name, pool.Yes)
	case "serve":
		agyStore, err := agypool.Open()
		if err != nil {
			return err
		}
		return poolServe(ctx, out, agyStore, pool)
	case "install-service":
		agyStore, err := agypool.Open()
		if err != nil {
			return err
		}
		return poolInstallService(out, agyStore, pool)
	}
	return fmt.Errorf("unknown codex-pool command %q", pool.Command)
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

func withRetries[T any](out io.Writer, signIn func() (T, error)) (T, error) {
	for try := 1; ; try++ {
		result, err := signIn()
		if err == nil || !errors.Is(err, gemini.ErrCodeRefused) || try == signInTries {
			return result, err
		}
		fmt.Fprintf(out, "\n%s.\nHere is a fresh link (%d of %d); paste its code soon after Google shows it.\n\n", gemini.ErrCodeRefused, try+1, signInTries)
	}
}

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
	printGroups(out, agypool.Spec, func(now time.Time) (accountpool.Status, error) { return store.Snapshot(now) }, res.Name)
	return nil
}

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
	printGroups(out, agypool.Spec, func(now time.Time) (accountpool.Status, error) { return store.Snapshot(now) }, name)
	return nil
}

func codexPoolAdd(ctx context.Context, out io.Writer, store codexpool.Store, pool *input.PoolRequest) error {
	if pool.Name != "" {
		fmt.Fprintf(out, "Adding Codex account %s.\n", pool.Name)
	} else {
		fmt.Fprintln(out, "Adding a Codex account.")
	}
	res, err := store.Add(ctx, codexpool.SignInIO{
		Stdin:       os.Stdin,
		Output:      out,
		Passthrough: outputIsTerminal(out),
		DeviceAuth:  pool.NoBrowser || pool.DeviceAuth,
	}, codexpool.AddOptions{
		Name: pool.Name, Priority: pool.Priority, PrioritySet: pool.PrioritySet, Manual: pool.Manual,
	})
	if err != nil {
		return err
	}
	if res.Existing != "" {
		fmt.Fprintf(out, "\nThat Codex account is already in the pool as %s; nothing changed.\n", res.Existing)
		return nil
	}
	if problem := codexpool.ProbeError(res.Name, res.Outcome); problem != nil {
		fmt.Fprintf(out, "\nAdded %s, but the check after its sign-in did not pass.\n", res.Name)
		return problem
	}
	fmt.Fprintf(out, "\nAdded %s: signed in and working.\n", res.Name)
	if pool.Name == "" && !res.FromEmail {
		fmt.Fprintf(out, "codex did not report an email address, so it is named %s. Give a name with `peeragent codex-pool add NAME` next time.\n", res.Name)
	}
	printGroups(out, codexpool.Spec, func(now time.Time) (accountpool.Status, error) { return store.Snapshot(now) }, res.Name)
	return nil
}

func codexPoolSignIn(ctx context.Context, out io.Writer, store codexpool.Store, name string, deviceAuth bool) error {
	fmt.Fprintf(out, "Signing Codex account %s in again.\n", name)
	res, err := store.SignIn(ctx, name, codexpool.SignInIO{
		Stdin:       os.Stdin,
		Output:      out,
		Passthrough: outputIsTerminal(out),
		DeviceAuth:  deviceAuth,
	})
	if err != nil {
		return err
	}
	if res.Twin != "" {
		fmt.Fprintf(out, "\nNote: %s is now the same Codex account as %s.\n", name, res.Twin)
	}
	if problem := codexpool.ProbeError(name, res.Outcome); problem != nil {
		fmt.Fprintf(out, "\n%s is signed in, but the check after it did not pass.\n", name)
		return problem
	}
	fmt.Fprintf(out, "\n%s: signed in and working.\n", name)
	printGroups(out, codexpool.Spec, func(now time.Time) (accountpool.Status, error) { return store.Snapshot(now) }, name)
	return nil
}

// outputIsTerminal says out is an interactive terminal, where an agent CLI's
// own output, colors included, passes through untouched; anywhere else it is
// written as plain text.
func outputIsTerminal(out io.Writer) bool {
	f, ok := out.(*os.File)
	return ok && termtext.IsTerminal(f)
}

func printGroups(out io.Writer, spec *accountpool.Spec, snapshot func(time.Time) (accountpool.Status, error), name string) {
	status, err := snapshot(time.Now().UTC())
	if err != nil {
		return
	}
	table := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	for _, account := range status.Accounts {
		if account.Name == name {
			for _, group := range account.Groups {
				fmt.Fprintf(table, "  %s\t%s\n", capitalized(spec.GroupLabel(group.Group)), groupState(account, group, status.Now))
				for _, line := range quotaLines(group, status) {
					fmt.Fprintf(table, "  \t%s\n", line)
				}
			}
			for _, line := range codexpool.FormatResetSummary(account.ResetOptions, status.Now) {
				fmt.Fprintf(table, "  \t%s\n", line)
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

func reportCodexProbe(out io.Writer, store codexpool.Store, name string, outcome codexpool.Outcome) error {
	if err := codexpool.ProbeError(name, outcome); err != nil {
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

func codexPoolRemove(out io.Writer, store codexpool.Store, name string, yes bool) error {
	_, _ = store.EnsureAdopted()
	cfg, _, err := store.Load()
	if err != nil {
		return err
	}
	acc, ok := cfg.Find(name)
	if !ok {
		return fmt.Errorf("the account pool has no account named %s", name)
	}
	if !yes {
		if acc.Home != "" {
			return fmt.Errorf("removing %s takes it out of the pool without deleting its existing folder (%s); run `peeragent codex-pool remove %s --yes` to go ahead", name, acc.Home, name)
		}
		return fmt.Errorf("removing %s deletes its folder (%s) with its sign-in and every conversation in it; run `peeragent codex-pool remove %s --yes` to go ahead", name, store.ManagedAccountDir(name), name)
	}
	externalHome, err := store.Remove(name)
	if err != nil {
		return err
	}
	if externalHome {
		fmt.Fprintf(out, "Removed %s from the pool (kept existing folder %s).\n", name, acc.Home)
		return nil
	}
	fmt.Fprintf(out, "Removed %s and deleted its folder.\n", name)
	return nil
}

func poolStatus(out io.Writer, store agypool.Store, asJSON bool) error {
	return renderPoolStatus(out, agypool.Spec, store.Root, func(now time.Time) (accountpool.Status, error) {
		return store.Snapshot(now)
	}, asJSON)
}

// Keep a single copy of the detailed account data in the default group's
// order. Each group has its own complete sequence, including unavailable rows.
func orderedAccounts[T any](accounts []T, orders []accountpool.SpendOrder, name func(T) string) []T {
	if len(orders) == 0 {
		return accounts
	}
	byName := make(map[string]T, len(accounts))
	for _, a := range accounts {
		byName[name(a)] = a
	}
	out := make([]T, 0, len(accounts))
	for _, place := range orders[0].Entries {
		out = append(out, byName[place.Name])
	}
	return out
}

func printOrders(out io.Writer, orders []accountpool.SpendOrder, now time.Time) {
	for _, order := range orders {
		if len(order.Entries) == 0 {
			continue
		}
		label := capitalized(order.Group)
		if order.Group == gemini.QuotaGroupNonGoogle {
			label = "Opus"
		}
		fmt.Fprintf(out, "%s spend order\n", label)
		for i, p := range order.Entries {
			fmt.Fprintf(out, "  %d. %s · %s\n", i+1, p.Name, accountpool.FormatPlaceReason(p, now))
		}
	}
}

func renderPoolStatus(out io.Writer, spec *accountpool.Spec, root string, snapshot func(time.Time) (accountpool.Status, error), asJSON bool) error {
	status, err := snapshot(time.Now().UTC())
	if err != nil {
		return err
	}
	status.Accounts = orderedAccounts(status.Accounts, status.Orders, func(a accountpool.AccountStatus) string { return a.Name })
	if asJSON {
		encoder := json.NewEncoder(out)
		encoder.SetIndent("", "  ")
		return encoder.Encode(status)
	}
	defer pageAddress(out, spec.CommandName)
	if len(status.Accounts) == 0 {
		if spec.Provider == "codex" {
			fmt.Fprintf(out, "The Codex account pool (%s) has no accounts: Codex jobs run on codex's own sign-in.\nAdd one with `peeragent codex-pool add NAME`.\n", root)
		} else {
			fmt.Fprintf(out, "The account pool (%s) has no accounts: Gemini jobs run on agy's own sign-in.\nAdd one with `peeragent agy-pool add`.\n", root)
		}
		return nil
	}
	fmt.Fprintf(out, "Account pool: %s\n\n", root)
	for _, group := range status.Groups {
		line := fmt.Sprintf("%s: %d ready, %d spent", capitalized(group.Label), group.Ready, group.Spent)
		if group.Waiting > 0 {
			line += fmt.Sprintf(", %d waiting", group.Waiting)
		}
		line += fmt.Sprintf(", %d cooling, %d need sign-in", group.Cooling, group.SignIn)
		if group.Active != "" {
			line += "; active " + group.Active
		}
		if group.FirstBack.Equal(status.Now) {
			line += "; first back now"
		} else if !group.FirstBack.IsZero() {
			line += "; first back " + accountpool.CeilSecond(group.FirstBack).Format(time.RFC3339)
		}
		if np := group.NextPrime; np != nil {
			switch {
			case np.Running:
				line += "; priming " + np.Account + " now"
			case np.Due:
				line += "; next priming: " + np.Account + " now"
			default:
				line += "; next priming: " + np.Account + " at " + when(np.At, status.Now)
			}
		}
		fmt.Fprintln(out, line)
	}
	fmt.Fprintln(out)
	printOrders(out, status.Orders, status.Now)
	fmt.Fprintln(out)
	table := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	for _, account := range status.Accounts {
		flags := []string{fmt.Sprintf("priority %d", account.Priority)}
		if account.ResetOptions != nil && account.ResetOptions.PlanType != "" {
			flags = append(flags, "plan "+account.ResetOptions.PlanType)
		}
		if !account.Enabled {
			flags = append(flags, "disabled")
		}
		if !account.Automatic {
			flags = append(flags, "manual (only with --account)")
		}
		switch account.SignIn {
		case "needs_sign_in":
			flags = append(flags, "needs sign-in: peeragent "+spec.CommandName+" login "+account.Name)
		case "needs_verification":
			step := "Google asks to verify it"
			if account.VerificationURL != "" {
				step += " at " + account.VerificationURL
			}
			flags = append(flags, step+", then peeragent "+spec.CommandName+" login "+account.Name)
		default:
			flags = append(flags, "signed in")
		}
		if !account.LastUsedAt.IsZero() {
			flags = append(flags, "last used "+when(account.LastUsedAt, status.Now))
		}
		fmt.Fprintf(table, "%s\t%s\n", account.Name, strings.Join(flags, ", "))
		for _, group := range account.Groups {
			fmt.Fprintf(table, "  %s\t%s\n", capitalized(spec.GroupLabel(group.Group)), groupState(account, group, status.Now))
			if !group.FirstByCredit.IsZero() {
				fmt.Fprintf(table, "  \tFirst because a planned credit expires %s\n", when(group.FirstByCredit, status.Now))
			}
			if slot := slotLine(group, status.Now); slot != "" {
				fmt.Fprintf(table, "  \t%s\n", slot)
			}
			if prime := primeLine(group, status.Now); prime != "" {
				fmt.Fprintf(table, "  \t%s\n", prime)
			}
			for _, line := range quotaLines(group, status) {
				fmt.Fprintf(table, "  \t%s\n", line)
			}
		}
		if account.BankedResets > 0 {
			fmt.Fprintf(table, "  \t%d banked reset(s) you can claim in the desktop app\n", account.BankedResets)
		}
		for _, line := range codexpool.FormatResetSummary(account.ResetOptions, status.Now) {
			fmt.Fprintf(table, "  \t%s\n", line)
		}
		if !account.UsageFailedAt.IsZero() {
			fmt.Fprintf(table, "  \tUsage read failed %s ago\n", status.Now.Sub(account.UsageFailedAt).Round(time.Second))
		}
		for id := range account.PlannedResets {
			if plan, ok := account.ScheduledResets[id]; ok {
				fmt.Fprintf(table, "  \tPlanned reset credit %s at limit or %s before expiry (%s)\n", id, plan.At.Local().Format(time.RFC3339), plan.ExpiresAt.Local().Format(time.RFC3339))
				if plan.Failure != "" {
					fmt.Fprintf(table, "  \tScheduled reset failed: %s. Retrying %s\n", plan.Failure, plan.RetryAt.Local().Format(time.RFC3339))
				}
			} else {
				fmt.Fprintf(table, "  \tPlanned reset credit %s\n", id)
			}
		}
		for _, job := range account.Running {
			fmt.Fprintf(table, "  running\t%s %s (%s)\n", job.JobID, job.Model, job.CWD)
		}
	}
	for _, e := range status.ResetEvents {
		fmt.Fprintf(table, "%s\t%s %s\n", e.At.Local().Format(time.RFC3339), e.Account, e.Text)
	}
	err = table.Flush()
	fmt.Fprintln(out)
	return err
}

func pageAddress(out io.Writer, cmdName string) {
	address := fmt.Sprintf("http://127.0.0.1:%d/", input.DefaultPagePort)
	client := http.Client{Timeout: 50 * time.Millisecond}
	if response, err := client.Head(address); err == nil {
		_ = response.Body.Close()
		fmt.Fprintf(out, "Accounts page: %s\n", address)
		return
	}
	fmt.Fprintf(out, "Accounts page: not running; start it with `peeragent %s serve`, or keep it running with `peeragent %s install-service`.\n", cmdName, cmdName)
}

func capitalized(text string) string {
	if text == "" {
		return text
	}
	return strings.ToUpper(text[:1]) + text[1:]
}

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
		return fmt.Sprintf("%dd %dh", days, d/time.Hour)
	}
	if d >= time.Hour {
		return fmt.Sprintf("%dh %dm", d/time.Hour, d%time.Hour/time.Minute)
	}
	return fmt.Sprintf("%dm", d/time.Minute)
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

func quotaLines(group accountpool.AccountGroupStatus, status accountpool.Status) []string {
	q := group.Quota
	if !status.QuotaReadable || q == nil {
		return nil
	}
	var lines []string
	for _, w := range accountpool.SortWindows(q.Windows) {
		line := fmt.Sprintf("%s %d%% left", accountpool.WindowName(w.Window), int(w.Fraction*100))
		switch {
		case !w.HasFixedReset(q.ReadAt):
			line += ", " + accountpool.NotStarted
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

func groupState(account accountpool.AccountStatus, group accountpool.AccountGroupStatus, now time.Time) string {
	state := group.State
	switch group.State {
	case "held":
		state = accountpool.RefusalHoldSummary(group.HeldAt, group.FreeSince, group.HeldUntil, now)
	case "at_limit":
		state = "limit reached until " + when(group.HeldUntil, now)
		if group.Stop != "" {
			state += ": " + group.Stop
		}
	case "spent":
		state = "spent until " + when(group.HeldUntil, now)
		if group.Stop != "" {
			state += ": " + group.Stop
		}
	case "waiting":
		state = "waiting for its slot until " + when(group.SlotHoldUntil, now)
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
	if !group.NextReset.IsZero() && group.State != "spent" && group.State != "held" && (group.Quota == nil || group.Quota.Stale) {
		state += "; next known reset " + when(group.NextReset, now)
	}
	return state
}

func slotLine(group accountpool.AccountGroupStatus, now time.Time) string {
	if group.Slot.IsZero() || group.State == "disabled" {
		return ""
	}
	if group.State == "waiting" {
		if group.Slot.After(group.SlotHoldUntil) {
			return "Projected weekly slot: " + when(group.Slot, now)
		}
		return ""
	}
	if !group.Slot.After(now) {
		return "Weekly slot: now (priming due)"
	}
	return "Next weekly slot: " + when(group.Slot, now)
}

func primeLine(group accountpool.AccountGroupStatus, now time.Time) string {
	p := group.Priming
	if p == nil {
		return ""
	}
	switch p.State {
	case "running":
		return "Priming: running now"
	case "retrying":
		if p.NextRetry > 0 && !p.NextRetryAt.IsZero() {
			return fmt.Sprintf("Priming: attempt %d failed (%s); retry %d of %d at %s", p.Attempts, p.Error, p.NextRetry, p.MaxRetries, when(p.NextRetryAt, now))
		}
		return fmt.Sprintf("Priming: attempt %d failed (%s); will retry", p.Attempts, p.Error)
	case "failed":
		return fmt.Sprintf("Priming failed (%s): %s", when(p.At, now), p.Error)
	}
	return ""
}

type planOutput struct {
	Root    string                 `json:"root"`
	Now     time.Time              `json:"now"`
	Groups  []accountpool.SlotPlan `json:"groups"`
	MinHold []accountpool.SlotPlan `json:"min_hold,omitempty"`
}

func poolPlan(out io.Writer, store agypool.Store, asJSON, compare bool) error {
	return renderPoolPlan(out, agypool.Spec, store.Root, store.LoadReadOnly, asJSON, compare)
}

func renderPoolPlan(out io.Writer, spec *accountpool.Spec, root string, load func() (accountpool.Config, accountpool.State, error), asJSON, compare bool) error {
	cfg, st, err := load()
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	report := planOutput{Root: root, Now: now}
	for _, group := range spec.Groups {
		report.Groups = append(report.Groups, accountpool.PlanGroup(spec, cfg, st, group, now))
		if compare {
			report.MinHold = append(report.MinHold, accountpool.PlanGroupMinHold(spec, cfg, st, group, now))
		}
	}
	if asJSON {
		encoder := json.NewEncoder(out)
		encoder.SetIndent("", "  ")
		return encoder.Encode(report)
	}
	if len(cfg.Accounts) == 0 {
		fmt.Fprintf(out, "The account pool (%s) has no accounts.\n", root)
		return nil
	}
	fmt.Fprintf(out, "Stagger plan (read-only) for %s at %s\n", root, now.Format(time.RFC3339))
	for i, plan := range report.Groups {
		fmt.Fprintln(out)
		printSlotPlan(out, plan, "simulated rule", now)
		if compare && i < len(report.MinHold) {
			fmt.Fprintln(out)
			printSlotPlan(out, report.MinHold[i], "hold-minimising", now)
		}
	}
	return nil
}

func printSlotPlan(out io.Writer, plan accountpool.SlotPlan, label string, now time.Time) {
	fmt.Fprintf(out, "%s (%s; %d enabled accounts, spacing %s):\n", capitalized(plan.Label), label, plan.Accounts, shortDuration(plan.Spacing))
	if len(plan.Slots) == 0 {
		fmt.Fprintln(out, "  no enabled automatic accounts")
		return
	}
	table := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(table, "  Account\tCurrent week\tNext slot (UTC)\tHold")
	for _, slot := range plan.Slots {
		week := "not started"
		if !slot.WeekEnds.IsZero() {
			week = fmt.Sprintf("ends %s", slot.WeekEnds.UTC().Format("2006-01-02 15:04Z"))
		}
		next := slot.NextSlot.UTC().Format("2006-01-02 15:04Z")
		hold := "none (prime at once)"
		switch {
		case !slot.HeldUntil.IsZero():
			hold = fmt.Sprintf("waiting for its slot until %s (%s from now)", slot.HeldUntil.UTC().Format("2006-01-02 15:04Z"), shortDuration(slot.HeldUntil.Sub(now).Round(time.Minute)))
		case slot.DueNow:
			hold = "slot passed (prime at once)"
		case slot.Hold > 0:
			hold = fmt.Sprintf("%s after week ends", shortDuration(slot.Hold.Round(time.Minute)))
		case !slot.WeekEnds.IsZero():
			hold = "0m (prime at reset)"
		}
		fmt.Fprintf(table, "  %s\t%s\t%s\t%s\n", slot.Account, week, next, hold)
	}
	_ = table.Flush()
	fmt.Fprintf(out, "  Cycle week-end hold: %s; total to even spacing: %s\n",
		shortDuration(plan.WeekEndHold.Round(time.Minute)),
		shortDuration(plan.ConvergenceHold.Round(time.Minute)))
	if np := plan.NextPrime; np != nil {
		if np.DueNow {
			fmt.Fprintf(out, "  Next priming: %s now\n", np.Account)
		} else {
			fmt.Fprintf(out, "  Next priming: %s at %s (%s)\n", np.Account, np.NextSlot.UTC().Format("2006-01-02 15:04Z"), when(np.NextSlot, now))
		}
	}
}

func claudeStatus(out io.Writer, store claudepool.Store, asJSON bool) error {
	v, err := store.Snapshot(time.Now().UTC())
	if err != nil {
		return err
	}
	if err := store.AddSavedResets(&v, time.Now().UTC()); err != nil {
		fmt.Fprintln(os.Stderr, err)
	}
	v.Accounts = orderedAccounts(v.Accounts, v.Orders, func(a claudepool.Account) string { return a.Name })
	if asJSON {
		return json.NewEncoder(out).Encode(v)
	}
	if v.Gateway {
		fmt.Fprintln(out, "Claude · gateway running")
		if t := v.Traffic; t != nil {
			fmt.Fprintf(out, "%d active · %d queued · %d per session · %d per account · %d turns completed · %d provider rate limits since start\n", t.Active, t.Waiting, t.PerSession, t.PerAccount, t.Completed, t.Limited)
		}
	} else {
		fmt.Fprintln(out, "Claude · gateway off · routing preview")
	}
	switch {
	case v.Compress && v.Traffic != nil && v.Traffic.CompressRefused:
		fmt.Fprintln(out, "Request compression on, but Anthropic refused it: off until the gateway restarts")
	case v.Compress:
		fmt.Fprintln(out, "Request compression on")
	}
	if len(v.Accounts) == 0 {
		fmt.Fprintln(out, "No accounts configured.")
	}
	if v.Split.Enabled {
		scope := "all available accounts"
		if v.Split.Top > 0 {
			scope = fmt.Sprintf("the top %d by priority", v.Split.Top)
		}
		fmt.Fprintf(out, "Split new sessions across %d of %s · Fable independent\n", v.Split.Across, scope)
	}
	now := time.Now().UTC()
	printOrders(out, v.Orders, now)
	for _, a := range v.Accounts {
		g := a.Groups[0]
		state := g.State
		if g.RefusalHeld {
			state = "held (" + accountpool.RefusalHoldSummary(g.HeldAt, g.FreeSince, g.HeldUntil, now) + ")"
		}
		fmt.Fprintf(out, "%s  %s", a.Name, state)
		if g.Quota != nil {
			if g.Quota.Stale {
				fmt.Fprint(out, "  (stale)")
			}
			for _, w := range accountpool.SortWindows(g.Quota.Windows) {
				reset := "not started"
				if w.HasFixedReset(g.Quota.ReadAt) {
					reset = "resets " + when(w.ResetAt, now)
				}
				fmt.Fprintf(out, "  %s %.0f%% left (limit %d%% used, %s)", w.Window, w.Fraction*100, a.Limits[w.Window], reset)
			}
		}
		fmt.Fprintln(out)
		if a.SavedResets != nil {
			for _, r := range a.SavedResets.Resets {
				if r.Left == 0 {
					continue
				}
				fmt.Fprintf(out, "  %d saved reset(s) noted", r.Left)
				if r.Label != "" {
					fmt.Fprintf(out, " · %s", r.Label)
				}
				if !r.ExpiresAt.IsZero() {
					fmt.Fprintf(out, " · expires %s", when(r.ExpiresAt, time.Now()))
				}
				fmt.Fprintln(out)
			}
		}
	}
	for _, key := range []string{"claude", "fable", "opus", "sonnet", "haiku"} {
		if name := v.Routes[key]; name != "" {
			fmt.Fprintf(out, "%s → %s\n", key, name)
		} else if at := v.FirstBack[key]; !at.IsZero() {
			fmt.Fprintf(out, "%s first back %s\n", key, accountpool.CeilSecond(at).Format(time.RFC3339))
		}
	}
	return nil
}
