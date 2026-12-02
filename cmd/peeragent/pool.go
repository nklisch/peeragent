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
		if err := requireAccount(store, pool.Name); err != nil {
			return err
		}
		return poolSignIn(ctx, out, store, pool.Name, pool.NoBrowser)
	case "test":
		if err := requireAccount(store, pool.Name); err != nil {
			return err
		}
		return poolTest(ctx, out, store, pool.Name)
	case "enable", "disable":
		enabled := pool.Command == "enable"
		kind := agypool.EventDisabled
		if enabled {
			kind = agypool.EventEnabled
		}
		said := "Disabled " + pool.Name
		if enabled {
			said = "Enabled " + pool.Name
		}
		return changeAccount(out, store, pool.Name, kind, said, func(account *agypool.Account) {
			account.Enabled = enabled
		})
	case "priority":
		return changeAccount(out, store, pool.Name, agypool.EventPriority, fmt.Sprintf("%s now has priority %d (lower is taken first among equals)", pool.Name, pool.Priority), func(account *agypool.Account) {
			account.Priority = pool.Priority
		})
	case "remove":
		return poolRemove(out, store, pool.Name, pool.Yes)
	}
	return fmt.Errorf("unknown agy-pool command %q", pool.Command)
}

func requireAccount(store agypool.Store, name string) error {
	cfg, _, err := store.Load()
	if err != nil {
		return err
	}
	if !cfg.Has(name) {
		return fmt.Errorf("the account pool has no account named %s; add it with `peeragent agy-pool add %s`", name, name)
	}
	return nil
}

// poolAdd signs a new account in, then names it: by NAME when one is given,
// else by the email agy says it signed in as. Adding a Google account the
// pool already has changes nothing.
func poolAdd(ctx context.Context, out io.Writer, store agypool.Store, pool *input.PoolRequest) error {
	if pool.Name != "" {
		cfg, _, err := store.Load()
		if err != nil {
			return err
		}
		if cfg.Has(pool.Name) {
			return fmt.Errorf("%s is already in the pool; sign it in again with `peeragent agy-pool login %s`", pool.Name, pool.Name)
		}
	}
	dir, err := store.PrepareNew()
	if err != nil {
		return err
	}
	adopted := false
	defer func() {
		if !adopted {
			_ = store.Discard(dir)
		}
	}()
	who := pool.Name
	if who == "" {
		who = "the new account"
	}
	email, err := signIn(ctx, out, dir, who, pool.NoBrowser)
	if err != nil {
		return fmt.Errorf("%w; nothing was added", err)
	}
	fmt.Fprintln(out, "\nSigned in. Testing it without spending quota...")
	outcome := gemini.Probe(ctx, dir)
	if email == "" {
		email = gemini.AccountEmail(dir)
	}
	now := time.Now().UTC()
	var name string
	var fromEmail bool
	var existing agypool.Account
	duplicate := false
	err = store.Update(now, func(cfg *agypool.Config, st *agypool.State) ([]agypool.Event, error) {
		if prior, ok := cfg.WithEmail(email); ok {
			existing, duplicate = prior, true
			return nil, nil
		}
		name = pool.Name
		if name == "" {
			name, fromEmail = agypool.NameFor(*cfg, email)
		}
		if cfg.Has(name) {
			return nil, fmt.Errorf("%s is already in the pool; nothing was added", name)
		}
		if err := store.Adopt(dir, name); err != nil {
			return nil, err
		}
		adopted = true
		priority := 0
		for _, account := range cfg.Accounts {
			priority = max(priority, account.Priority+1)
		}
		if pool.PrioritySet {
			priority = pool.Priority
		}
		cfg.Accounts = append(cfg.Accounts, agypool.Account{Name: name, Priority: priority, Enabled: true, Automatic: !pool.Manual, Email: email})
		*st = agypool.SignedIn(*st, name)
		events := []agypool.Event{{At: now, Kind: agypool.EventAdded, Account: name}, {At: now, Kind: agypool.EventSignedIn, Account: name}}
		return append(events, recordProbe(st, name, outcome, now)...), nil
	})
	if err != nil {
		return err
	}
	if duplicate {
		fmt.Fprintf(out, "%s is already in the pool as %s; nothing changed.\n", email, existing.Name)
		return nil
	}
	switch {
	case pool.Name != "":
		fmt.Fprintf(out, "Added %s to the account pool (%s).\n", name, store.AccountDir(name))
	case fromEmail:
		fmt.Fprintf(out, "Added %s to the account pool, named after its email (%s).\n", name, store.AccountDir(name))
	default:
		fmt.Fprintf(out, "agy did not say which Google account this is, so it is named %s (%s). Give a name with `peeragent agy-pool add NAME` next time.\n", name, store.AccountDir(name))
	}
	return reportProbe(out, name, outcome)
}

// signIn runs agy's sign-in on a folder, relaying Google's link and the code
// typed here. It returns the account's email when agy's output named it.
func signIn(ctx context.Context, out io.Writer, dir, who string, noBrowser bool) (string, error) {
	fmt.Fprintf(out, "Starting Antigravity's sign-in for %s.\n", who)
	return gemini.Login(ctx, gemini.LoginOptions{
		GeminiDir: dir,
		Code:      os.Stdin,
		Output:    out,
		OnLink: func(link string) {
			fmt.Fprintf(out, "\npeeragent: sign %s in at this link: %s\n", who, link)
			if !noBrowser && browserAvailable() && openBrowser(link) == nil {
				fmt.Fprintln(out, "peeragent: opened it in your browser.")
			}
			fmt.Fprintln(out, "peeragent: sign in with the Google account you want, then paste the code the page shows here and press Enter.")
			fmt.Fprintln(out)
		},
	})
}

// poolSignIn signs an account of the pool in again, then proves the sign-in
// with a test and keeps the email agy names.
func poolSignIn(ctx context.Context, out io.Writer, store agypool.Store, name string, noBrowser bool) error {
	if err := store.Prepare(name); err != nil {
		return err
	}
	dir := store.AccountDir(name)
	email, err := signIn(ctx, out, dir, name, noBrowser)
	now := time.Now().UTC()
	if err != nil {
		_ = store.Update(now, func(*agypool.Config, *agypool.State) ([]agypool.Event, error) {
			return []agypool.Event{{At: now, Kind: agypool.EventSignInFailed, Account: name, Text: err.Error()}}, nil
		})
		return fmt.Errorf("%w; try again with `peeragent agy-pool login %s`", err, name)
	}
	fmt.Fprintf(out, "\n%s is signed in. Testing it without spending quota...\n", name)
	outcome := gemini.Probe(ctx, dir)
	if email == "" {
		email = gemini.AccountEmail(dir)
	}
	var twin string
	if err := store.Update(now, func(cfg *agypool.Config, st *agypool.State) ([]agypool.Event, error) {
		if prior, ok := cfg.WithEmail(email); ok && prior.Name != name {
			twin = prior.Name
		}
		for i := range cfg.Accounts {
			if cfg.Accounts[i].Name == name && email != "" {
				cfg.Accounts[i].Email = email
			}
		}
		*st = agypool.SignedIn(*st, name)
		events := []agypool.Event{{At: now, Kind: agypool.EventSignedIn, Account: name}}
		return append(events, recordProbe(st, name, outcome, now)...), nil
	}); err != nil {
		return err
	}
	if twin != "" {
		fmt.Fprintf(out, "Note: %s is now the same Google account as %s.\n", name, twin)
	}
	return reportProbe(out, name, outcome)
}

// poolTest opens a session on the account without a prompt and records what
// agy answered.
func poolTest(ctx context.Context, out io.Writer, store agypool.Store, name string) error {
	outcome := gemini.Probe(ctx, store.AccountDir(name))
	now := time.Now().UTC()
	if err := store.Update(now, func(cfg *agypool.Config, st *agypool.State) ([]agypool.Event, error) {
		return recordProbe(st, name, outcome, now), nil
	}); err != nil {
		return err
	}
	return reportProbe(out, name, outcome)
}

// recordProbe changes the state by what a test of the account showed.
func recordProbe(st *agypool.State, name string, outcome gemini.Outcome, now time.Time) []agypool.Event {
	switch outcome.Kind {
	case gemini.KindSuccess:
		*st = agypool.SignedIn(*st, name)
	case gemini.KindSignIn, gemini.KindVerification:
		var events []agypool.Event
		*st, events = agypool.Observe(*st, name, "", outcome, "", now)
		return events
	}
	return []agypool.Event{{At: now, Kind: agypool.EventTested, Account: name, Text: outcome.Message}}
}

func reportProbe(out io.Writer, name string, outcome gemini.Outcome) error {
	switch outcome.Kind {
	case gemini.KindSuccess:
		fmt.Fprintf(out, "%s works: agy opened a session on it.\n", name)
		return nil
	case gemini.KindSignIn:
		return fmt.Errorf("%s is not signed in (%s); sign it in with `peeragent agy-pool login %s`", name, outcome.Message, name)
	case gemini.KindVerification:
		return fmt.Errorf("Google wants %s verified (%s); then run `peeragent agy-pool login %s`", name, outcome.Message, name)
	}
	message := outcome.Message
	if message == "" {
		message = "agy stopped without an answer"
	}
	return fmt.Errorf("testing %s failed: %s", name, message)
}

func changeAccount(out io.Writer, store agypool.Store, name, kind, said string, change func(*agypool.Account)) error {
	now := time.Now().UTC()
	err := store.Update(now, func(cfg *agypool.Config, _ *agypool.State) ([]agypool.Event, error) {
		for i := range cfg.Accounts {
			if cfg.Accounts[i].Name == name {
				change(&cfg.Accounts[i])
				return []agypool.Event{{At: now, Kind: kind, Account: name, Text: said}}, nil
			}
		}
		return nil, fmt.Errorf("the account pool has no account named %s", name)
	})
	if err == nil {
		fmt.Fprintln(out, said+".")
	}
	return err
}

func poolRemove(out io.Writer, store agypool.Store, name string, yes bool) error {
	if err := requireAccount(store, name); err != nil {
		return err
	}
	if !yes {
		return fmt.Errorf("removing %s deletes its folder (%s) with its sign-in and every conversation in it; run `peeragent agy-pool remove %s --yes` to go ahead", name, store.AccountDir(name), name)
	}
	now := time.Now().UTC()
	err := store.Update(now, func(cfg *agypool.Config, st *agypool.State) ([]agypool.Event, error) {
		running, err := agypool.RunningJobs()
		if err != nil {
			return nil, err
		}
		if jobs := running[name]; len(jobs) > 0 {
			var ids []string
			for _, job := range jobs {
				ids = append(ids, job.JobID)
			}
			return nil, fmt.Errorf("%s has running jobs (%s); wait for them or cancel them first", name, strings.Join(ids, ", "))
		}
		kept := cfg.Accounts[:0]
		for _, account := range cfg.Accounts {
			if account.Name != name {
				kept = append(kept, account)
			}
		}
		cfg.Accounts = kept
		delete(st.Accounts, name)
		return []agypool.Event{{At: now, Kind: agypool.EventRemoved, Account: name}}, nil
	})
	if err != nil {
		return err
	}
	if err := store.RemoveFolder(name); err != nil {
		return fmt.Errorf("%s left the pool, but its folder could not be deleted: %w", name, err)
	}
	fmt.Fprintf(out, "Removed %s and deleted its folder.\n", name)
	return nil
}

func poolStatus(out io.Writer, store agypool.Store, asJSON bool) error {
	cfg, st, err := store.Load()
	if err != nil {
		return err
	}
	running, err := agypool.RunningJobs()
	if err != nil {
		return err
	}
	status := agypool.View(cfg, st, running, time.Now().UTC())
	status.Root = store.Root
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
			flags = append(flags, "Google asks to verify it at "+account.VerificationURL+", then peeragent agy-pool login "+account.Name)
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
