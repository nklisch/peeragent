package input

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/nklisch/peeragent/internal/agypool"
)

// validAccountName is agypool's rule: an account name is also its folder.
func validAccountName(name string) bool { return agypool.ValidName(name) }

// PoolRequest is one `peeragent agy-pool` command.
type PoolRequest struct {
	Command string
	Name    string
	// Priority is add's --priority, or priority's value; PrioritySet says
	// one was given.
	Priority    int
	PrioritySet bool
	Manual      bool
	NoBrowser   bool
	Yes         bool
	JSON        bool
}

const PoolUsage = `Usage:
  peeragent agy-pool add [NAME] [--priority N] [--manual] [--no-browser]
  peeragent agy-pool login NAME [--no-browser]
  peeragent agy-pool test NAME
  peeragent agy-pool status [--json]
  peeragent agy-pool enable|disable NAME
  peeragent agy-pool priority NAME N
  peeragent agy-pool remove NAME --yes`

func parsePool(args []string) (Request, error) {
	if len(args) == 0 {
		return Request{}, errors.New("agy-pool needs a command\n" + PoolUsage)
	}
	pool := &PoolRequest{Command: args[0]}
	var positionals []string
	allowed := map[string][]string{
		"add":      {"--priority", "--manual", "--no-browser"},
		"login":    {"--no-browser"},
		"test":     {},
		"status":   {"--json", "--text"},
		"enable":   {},
		"disable":  {},
		"priority": {},
		"remove":   {"--yes"},
	}
	options, known := allowed[pool.Command]
	if !known {
		return Request{}, fmt.Errorf("unknown agy-pool command %q\n%s", pool.Command, PoolUsage)
	}
	for i := 1; i < len(args); i++ {
		arg := args[i]
		if !strings.HasPrefix(arg, "-") || pool.Command == "priority" && len(positionals) == 1 && isInteger(arg) {
			positionals = append(positionals, arg)
			continue
		}
		if !contains(options, arg) {
			return Request{}, fmt.Errorf("agy-pool %s does not take %s\n%s", pool.Command, arg, PoolUsage)
		}
		switch arg {
		case "--priority":
			if i+1 >= len(args) || !isInteger(args[i+1]) {
				return Request{}, errors.New("--priority needs a whole number")
			}
			i++
			pool.Priority, _ = strconv.Atoi(args[i])
			pool.PrioritySet = true
		case "--manual":
			pool.Manual = true
		case "--no-browser":
			pool.NoBrowser = true
		case "--yes":
			pool.Yes = true
		case "--json":
			pool.JSON = true
		case "--text":
			pool.JSON = false
		}
	}
	want := 1
	switch pool.Command {
	case "status":
		want = 0
	case "priority":
		want = 2
	case "add":
		// Without a name the account is named by its email after sign-in.
		want = min(len(positionals), 1)
	}
	if len(positionals) != want {
		return Request{}, fmt.Errorf("agy-pool %s takes %d argument(s)\n%s", pool.Command, want, PoolUsage)
	}
	if want > 0 {
		pool.Name = positionals[0]
		if !validAccountName(pool.Name) {
			return Request{}, fmt.Errorf("account name %q: use letters, digits and . _ @ + -, starting with a letter or digit", pool.Name)
		}
	}
	if pool.Command == "priority" {
		if !isInteger(positionals[1]) {
			return Request{}, errors.New("agy-pool priority needs a whole number")
		}
		pool.Priority, _ = strconv.Atoi(positionals[1])
		pool.PrioritySet = true
	}
	return Request{Pool: pool, JSON: pool.JSON}, nil
}

func isInteger(text string) bool {
	_, err := strconv.Atoi(text)
	return err == nil
}

func contains(list []string, want string) bool {
	for _, item := range list {
		if item == want {
			return true
		}
	}
	return false
}
