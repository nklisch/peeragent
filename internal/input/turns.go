package input

import (
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"time"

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
	// list: one scope, or a scoped query (Query) over a repository,
	// checkouts and record roots with one source.
	Session     string
	Checkout    string
	Parked      bool
	Query       bool
	Repo        string
	Checkouts   []string
	RecordRoots []string
	Active      bool
	Live        bool
	Snapshot    bool
	Envelope    bool
	Progress    bool
	Since       *time.Time
	// park: the handles, those marked optional, and the set's mode. JobID set
	// on park is a follower adding to a sealed set (--job).
	Handles  []string
	Optional []string
	First    bool
	All      bool
	// finish: the report file.
	Report string
	// wait: continue a turn whose folder was removed in this folder instead.
	FreshIn string
}

const turnUsage = "job JOB | list (--session S | --checkout DIR | --parked | [--repo DIR] [--checkout DIR]... [--record-root DIR]... [--session S] [--snapshot | --live] [--active] [--since DUR] [--envelope]) | park HANDLE... [--first | --all] [--optional HANDLE]... [--job JOB] | finish --report FILE | wait (JOB [--fresh-in DIR] | --parked)"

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
	sinceText := ""
	for i := 0; i < len(rest); i++ {
		arg := rest[i]
		switch {
		case arg == "--json":
			req.JSON = true
		case arg == "--text":
			req.JSON = false
		case arg == "--active":
			turn.Active = true
		case arg == "--live":
			turn.Live = true
		case arg == "--snapshot":
			turn.Snapshot = true
		case arg == "--envelope":
			turn.Envelope = true
		case arg == "--progress":
			turn.Progress = true
		case strings.HasPrefix(arg, "--") && strings.Contains(arg, "=") && turnEqualsFlag[arg[:strings.Index(arg, "=")]]:
			// --flag=value, as scripts and native paths pass them.
			name, v, _ := strings.Cut(arg, "=")
			if strings.TrimSpace(v) == "" {
				return req, fmt.Errorf("%s requires a non-empty value", name)
			}
			if err := setTurnValue(turn, &sinceText, name, v); err != nil {
				return req, err
			}
		case turnValueFlag[arg]:
			v, err := value(i, arg)
			if err != nil {
				return req, err
			}
			i++
			if err := setTurnValue(turn, &sinceText, arg, v); err != nil {
				return req, err
			}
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
				if turn.Checkout == "" {
					turn.Checkout = v
				} else {
					turn.Checkouts = append(turn.Checkouts, v)
				}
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
		case arg == "--all" && turn.Command == "park":
			turn.All = true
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
		if turn.Query = listQuery(turn, sinceText); turn.Query {
			if err := validateListQuery(turn, positionals, sinceText); err != nil {
				return req, err
			}
			break
		}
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
		if turn.First && turn.All {
			return req, errors.New("park takes at most one of --first and --all")
		}
		turn.Handles = positionals
		if len(turn.Handles)+len(turn.Optional) == 0 {
			return req, errors.New("park names what this turn waits on: heavy:JOB_ID, a job number, an exit file, pid:PID or wait:FOLDER")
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

// turnValueFlag are the list query's value flags; each also takes --flag=value.
var turnValueFlag = map[string]bool{"--repo": true, "--record-root": true, "--since": true}

// turnEqualsFlag also accepts --flag=value.
var turnEqualsFlag = map[string]bool{"--repo": true, "--record-root": true, "--since": true, "--checkout": true, "--session": true}

func setTurnValue(turn *TurnRequest, since *string, name, v string) error {
	switch name {
	case "--repo":
		abs, err := filepath.Abs(v)
		if err != nil {
			return err
		}
		turn.Repo = abs
	case "--record-root":
		abs, err := filepath.Abs(v)
		if err != nil {
			return err
		}
		turn.RecordRoots = append(turn.RecordRoots, abs)
	case "--since":
		*since = v
	case "--session":
		turn.Session = strings.TrimSpace(v)
	case "--checkout":
		if turn.Checkout == "" {
			turn.Checkout = v
		} else {
			turn.Checkouts = append(turn.Checkouts, v)
		}
	}
	return nil
}

// listQuery says the list request is a scoped query rather than one of the
// three original scopes, whose bare forms keep their output.
func listQuery(turn *TurnRequest, since string) bool {
	if turn.Checkout != "" {
		turn.Checkouts = append([]string{turn.Checkout}, turn.Checkouts...)
	}
	return turn.Repo != "" || len(turn.RecordRoots) > 0 || turn.Live || turn.Snapshot || turn.Active || turn.Envelope ||
		turn.Progress || since != "" || len(turn.Checkouts) > 1 || (turn.Session != "" && len(turn.Checkouts) > 0)
}

func validateListQuery(turn *TurnRequest, positionals []string, since string) error {
	if len(positionals) > 0 {
		return fmt.Errorf("list takes no positional arguments; usage: peeragent %s", turnUsage)
	}
	if turn.Parked {
		return errors.New("list --parked takes no other scope")
	}
	if turn.Live && turn.Snapshot {
		return errors.New("list takes one source: --snapshot (the index) or --live (the stores now)")
	}
	if turn.Repo == "" && len(turn.Checkouts) == 0 && len(turn.RecordRoots) == 0 && turn.Session == "" {
		return errors.New("list needs a scope: --repo DIR, --checkout DIR, --record-root DIR or --session S")
	}
	if turn.Repo != "" {
		turn.Envelope = true
	}
	if !turn.Envelope && (len(turn.Checkouts) > 1 || len(turn.RecordRoots) > 0) {
		return errors.New("a list over several checkouts or record roots needs --envelope (or --repo): one reply with its coverage")
	}
	for i, ck := range turn.Checkouts {
		abs, err := filepath.Abs(ck)
		if err != nil {
			return err
		}
		turn.Checkouts[i] = abs
	}
	if since != "" {
		d, err := parseSince(since)
		if err != nil {
			return err
		}
		cut := time.Now().UTC().Add(-d)
		turn.Since = &cut
	}
	return nil
}

// parseSince reads a duration such as 48h, 90m or 2d.
func parseSince(v string) (time.Duration, error) {
	if days, ok := strings.CutSuffix(v, "d"); ok {
		n, err := strconv.Atoi(days)
		if err == nil && n > 0 {
			return time.Duration(n) * 24 * time.Hour, nil
		}
	}
	d, err := time.ParseDuration(v)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("--since takes a positive duration such as 48h or 2d, got %q", v)
	}
	return d, nil
}
