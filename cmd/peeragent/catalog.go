package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/nklisch/peeragent/internal/app"
	"github.com/nklisch/peeragent/internal/jobs"
)

const catalogUsage = `peeragent catalog — the job index's protocol, import and maintenance.

  peeragent catalog status
        The state root's protocol (file or catalog), its catalog, backlog,
        protocol conflicts and any running peeragent without the protocol.
  peeragent catalog import --preview --out FILE
        Build a catalog from this root's file indexes and folders into FILE
        (outside the root's serving paths), compare it with its sources and
        report counts and phase times. Reads the root; writes only FILE.
  peeragent catalog activate [--window 60s] [--assume-no-older-writers REASON]
        Switch this state root to the catalog under the exclusive mode guard:
        refuses while an older peeragent may write it, defers on a busy guard,
        aborts to files on any mismatch or when the window runs out.
  peeragent catalog rebuild [--window 60s] [--assume-no-older-writers REASON]
        Replace a selected catalog with a new generation built from surviving
        folders, archives and the current catalog.
  peeragent catalog repair JOB [--cwd DIR]
        Under the job's writer lock: clear a dead owner's lock, settle a lost
        worker and republish the job's row.
  peeragent catalog repair JOB --abandoned-start [--cwd DIR | --record-root DIR]
        Settle a running job no worker ever registered for, after inspection:
        no worker identity, no pid file, no result, and an unrecorded or
        dead starter.
  peeragent catalog forget JOB... [--cwd DIR | --record-root DIR]
        Remove settled jobs' record folders and every index entry naming
        them, under their writer locks. Refuses running and parked jobs.
  peeragent catalog prune [--budget N]
        Collect due folders, archives and expired metadata in bulk, and finish
        removals an interruption left.

PEERAGENT_STATE_DIR selects the state root, as for every command.
`

func runCatalogCommand(args []string) error {
	if len(args) == 0 || args[0] == "--help" || args[0] == "-h" {
		fmt.Print(catalogUsage)
		return nil
	}
	flags := map[string]string{}
	var positionals []string
	bools := map[string]bool{"--preview": true, "--abandoned-start": true}
	for i := 1; i < len(args); i++ {
		a := args[i]
		switch {
		case bools[a]:
			flags[a] = "1"
		case a == "--out" || a == "--window" || a == "--assume-no-older-writers" || a == "--cwd" || a == "--budget" || a == "--record-root":
			if i+1 >= len(args) {
				return fmt.Errorf("%s requires a value", a)
			}
			flags[a] = args[i+1]
			i++
		case len(a) > 0 && a[0] == '-':
			return fmt.Errorf("unknown catalog option %q; see peeragent catalog --help", a)
		default:
			positionals = append(positionals, a)
		}
	}
	window := time.Minute
	if v := flags["--window"]; v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 {
			return fmt.Errorf("--window takes a duration such as 60s")
		}
		window = d
	}
	out := json.NewEncoder(os.Stdout)
	out.SetIndent("", "  ")
	switch args[0] {
	case "status":
		st, err := jobs.StatusOfCatalog()
		if err != nil {
			return err
		}
		return out.Encode(st)
	case "import":
		if flags["--preview"] == "" || flags["--out"] == "" {
			return errors.New("catalog import takes --preview --out FILE; a selected root switches only through catalog activate")
		}
		dest, err := filepath.Abs(flags["--out"])
		if err != nil {
			return err
		}
		root, err := jobs.StateRoot()
		if err != nil {
			return err
		}
		start := time.Now()
		rep, err := jobs.ImportCatalog(root, dest, nil)
		if err != nil {
			return err
		}
		cmp, err := jobs.CompareCatalog(dest)
		if err != nil {
			return err
		}
		return out.Encode(map[string]any{"catalog": dest, "elapsed": time.Since(start).Round(time.Millisecond).String(),
			"import": rep, "compare": cmp, "match": cmp.Match()})
	case "activate", "rebuild":
		rep, err := jobs.Activate(jobs.ActivateOptions{Window: window, AssumeNoOlderWriters: flags["--assume-no-older-writers"], Rebuild: args[0] == "rebuild"})
		if encErr := out.Encode(rep); encErr != nil {
			return encErr
		}
		if err != nil {
			return exitStatus(3)
		}
		return nil
	case "repair":
		if len(positionals) != 1 {
			return errors.New("catalog repair takes one job id")
		}
		if err := jobs.ValidateID(positionals[0]); err != nil {
			return err
		}
		cwd := flags["--cwd"]
		if cwd != "" {
			var err error
			if cwd, err = filepath.Abs(cwd); err != nil {
				return err
			}
		}
		if flags["--abandoned-start"] != "" {
			if root := flags["--record-root"]; root != "" {
				abs, err := filepath.Abs(root)
				if err != nil {
					return err
				}
				msg, err := app.SettleAbandonedStartIn(jobs.StoreAt(abs), positionals[0])
				if err != nil {
					return err
				}
				fmt.Println("peeragent: " + msg)
				return nil
			}
			if cwd == "" {
				found, err := jobs.LookupJob(positionals[0])
				if err != nil {
					return err
				}
				cwd = found
			}
			msg, err := app.SettleAbandonedStart(positionals[0], cwd)
			if err != nil {
				return err
			}
			fmt.Println("peeragent: " + msg)
			return nil
		}
		msg, err := app.RepairJob(positionals[0], cwd)
		if err != nil {
			return err
		}
		fmt.Println("peeragent: " + msg)
		return nil
	case "forget":
		if len(positionals) == 0 {
			return errors.New("catalog forget takes job ids")
		}
		failed := 0
		for _, id := range positionals {
			if err := jobs.ValidateID(id); err != nil {
				return err
			}
			var store jobs.Store
			if root := flags["--record-root"]; root != "" {
				abs, err := filepath.Abs(root)
				if err != nil {
					return err
				}
				store = jobs.StoreAt(abs)
			} else {
				cwd := flags["--cwd"]
				if cwd == "" {
					found, err := jobs.LookupJob(id)
					if err != nil {
						return err
					}
					cwd = found
				}
				if cwd == "" {
					fmt.Fprintf(os.Stderr, "peeragent: %s: not indexed; pass --cwd DIR or --record-root DIR\n", id)
					failed++
					continue
				}
				store = jobs.NewStore(cwd)
			}
			if err := store.Forget(id); err != nil {
				fmt.Fprintf(os.Stderr, "peeragent: %s: %v\n", id, err)
				failed++
				continue
			}
			fmt.Printf("peeragent: forgot %s\n", id)
		}
		if failed > 0 {
			return exitStatus(3)
		}
		return nil
	case "prune":
		sel, err := jobs.CurrentSelection()
		if err != nil {
			return err
		}
		if !sel.Catalogued() {
			return errors.New("this state root serves files: launches and finishes prune them as before")
		}
		budget := 100000
		if v := flags["--budget"]; v != "" {
			if _, err := fmt.Sscanf(v, "%d", &budget); err != nil || budget <= 0 {
				return errors.New("--budget takes a positive count")
			}
		}
		recovered, err := jobs.RecoverRemovals(sel)
		if err != nil {
			return err
		}
		rep, err := jobs.MaintainCatalog(sel, budget, false)
		if err != nil {
			return err
		}
		return out.Encode(map[string]any{"recovered_removals": recovered, "pass": rep})
	}
	return fmt.Errorf("unknown catalog command %q; see peeragent catalog --help", args[0])
}
