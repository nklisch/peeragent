package input

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/nklisch/peeragent/internal/jobs"
)

// turnCommands are the verbs of a turn's lifecycle: read one job or a scoped
// list, register what a turn waits on or the report it hands back, and follow
// a job to its hand-off.
var turnCommands = map[string]bool{"job": true, "list": true, "park": true, "finish": true, "wait": true}

// TurnRequest is one turn command.
type TurnRequest struct {
	Command string
	JobID   string
	CWD     string
	// list: one scope.
	Session  string
	Checkout string
	Parked   bool
	// park: the handles, those marked optional, and the set's mode. JobID set
	// on park is a follower adding to a sealed set (--job).
	Handles  []string
	Optional []string
	First    bool
	// finish: the report file.
	Report string
	// wait: continue a turn whose folder was removed in this folder instead.
	FreshIn string
}

const turnUsage = "job JOB | list (--session S | --checkout DIR | --parked) | park HANDLE... [--first] [--optional HANDLE]... [--job JOB] | finish --report FILE | wait (JOB [--fresh-in DIR] | --parked)"

func parseTurn(args []string, getwd func() (string, error)) (Request, error) {
	turn := &TurnRequest{Command: args[0]}
	req := Request{JSON: true, Turn: turn}
	rest := args[1:]
	value := func(i int, name string) (string, error) {
		if i+1 >= len(rest) || strings.TrimSpace(rest[i+1]) == "" || strings.HasPrefix(rest[i+1], "-") {
			return "", fmt.Errorf("%s requires a non-empty value", name)
		}
		return rest[i+1], nil
	}
	var positionals []string
	for i := 0; i < len(rest); i++ {
		arg := rest[i]
		switch {
		case arg == "--json":
			req.JSON = true
		case arg == "--text":
			req.JSON = false
		case arg == "--cwd" || arg == "--session" || arg == "--checkout" || arg == "--report" || arg == "--fresh-in" || arg == "--job" || arg == "--optional":
			v, err := value(i, arg)
			if err != nil {
				return req, err
			}
			i++
			switch arg {
			case "--cwd":
				turn.CWD = v
			case "--session":
				turn.Session = strings.TrimSpace(v)
			case "--checkout":
				turn.Checkout = v
			case "--report":
				turn.Report = v
			case "--fresh-in":
				turn.FreshIn = v
			case "--job":
				turn.JobID = strings.TrimSpace(v)
			case "--optional":
				turn.Optional = append(turn.Optional, v)
			}
		case arg == "--first":
			turn.First = true
		case arg == "--parked":
			turn.Parked = true
		case arg == "--help" || arg == "-h":
			req.Help = true
			return req, nil
		case strings.HasPrefix(arg, "-"):
			return req, fmt.Errorf("unknown %s option %q; usage: peeragent %s", turn.Command, arg, turnUsage)
		default:
			positionals = append(positionals, arg)
		}
	}
	abs := func(path string) (string, error) {
		if path == "" {
			return "", nil
		}
		return filepath.Abs(path)
	}
	var err error
	if turn.CWD, err = abs(turn.CWD); err != nil {
		return req, err
	}
	switch turn.Command {
	case "job":
		if len(positionals) != 1 {
			return req, errors.New("job takes one job id: peeragent job JOB [--json|--text]")
		}
		turn.JobID = positionals[0]
	case "list":
		scopes := 0
		for _, set := range []bool{turn.Session != "", turn.Checkout != "", turn.Parked} {
			if set {
				scopes++
			}
		}
		if scopes != 1 || len(positionals) > 0 {
			return req, errors.New("list takes one scope: --session SESSION, --checkout DIR or --parked (a listing of every job is `peeragent --jobs --all`)")
		}
		if turn.Checkout, err = abs(turn.Checkout); err != nil {
			return req, err
		}
	case "park":
		turn.Handles = positionals
		if len(turn.Handles)+len(turn.Optional) == 0 {
			return req, errors.New("park names the handles this turn waits on: a heavy job number, exit file or pid:PID, bench-queue:ID or screenshot:ID")
		}
	case "finish":
		if turn.Report == "" || len(positionals) > 0 {
			return req, errors.New("finish takes --report FILE: the report this turn hands back")
		}
		if turn.Report, err = abs(turn.Report); err != nil {
			return req, err
		}
	case "wait":
		if turn.Parked {
			if len(positionals) > 0 || turn.FreshIn != "" {
				return req, errors.New("wait --parked follows every open suspended turn and takes no job")
			}
			break
		}
		if len(positionals) != 1 {
			return req, errors.New("wait takes one job id: peeragent wait JOB [--fresh-in DIR]")
		}
		turn.JobID = positionals[0]
		if turn.FreshIn, err = abs(turn.FreshIn); err != nil {
			return req, err
		}
	}
	if turn.JobID != "" {
		if err := jobs.ValidateID(turn.JobID); err != nil {
			return req, err
		}
	}
	if (turn.Command == "job" || turn.Command == "wait") && turn.JobID != "" && turn.CWD == "" {
		cwd, err := jobs.LookupJob(turn.JobID)
		if err != nil {
			return req, fmt.Errorf("lookup working directory (use --cwd to override): %w", err)
		}
		if cwd == "" && getwd != nil {
			if cwd, err = getwd(); err != nil {
				return req, err
			}
		}
		turn.CWD = cwd
	}
	if turn.Command == "park" && turn.JobID != "" && turn.CWD == "" {
		cwd, err := jobs.LookupJob(turn.JobID)
		if err != nil {
			return req, fmt.Errorf("lookup working directory (use --cwd to override): %w", err)
		}
		turn.CWD = cwd
	}
	req.CWD = turn.CWD
	return req, nil
}
