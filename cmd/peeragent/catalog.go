package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/nklisch/peeragent/internal/app"
	"github.com/nklisch/peeragent/internal/jobs"
)

const catalogUsage = `peeragent catalog — job record maintenance.

  peeragent catalog repair JOB [--cwd DIR]
        Under the job's writer lock: clear a dead owner's lock, settle a lost
        worker and republish the job's index entry.
  peeragent catalog repair JOB --abandoned-start [--cwd DIR | --record-root DIR]
        Settle a running job no worker ever registered for, after inspection:
        no worker identity, no pid file, no result, and an unrecorded or
        dead starter.
  peeragent catalog forget JOB... [--cwd DIR | --record-root DIR]
        Remove settled jobs' record folders and every index entry naming
        them, under their writer locks. Refuses running and parked jobs.

PEERAGENT_STATE_DIR selects the state root, as for every command.
`

func runCatalogCommand(args []string) error {
	if len(args) == 0 || args[0] == "--help" || args[0] == "-h" {
		fmt.Print(catalogUsage)
		return nil
	}
	flags := map[string]string{}
	var positionals []string
	bools := map[string]bool{"--abandoned-start": true}
	for i := 1; i < len(args); i++ {
		a := args[i]
		switch {
		case bools[a]:
			flags[a] = "1"
		case a == "--cwd" || a == "--record-root":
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
	switch args[0] {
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
	}
	return fmt.Errorf("unknown catalog command %q; see peeragent catalog --help", args[0])
}
