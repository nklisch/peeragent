package input

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/nklisch/peeragent/internal/accountpool"
)

// validAccountName is accountpool's rule: an account name is also its folder.
func validAccountName(name string) bool { return accountpool.ValidName(name) }

// PoolRequest is one `peeragent agy-pool` or `peeragent codex-pool` command.
type PoolRequest struct {
	// Provider is "agy", "codex" or "claude".
	Provider string
	Command  string
	Name     string
	// Priority is add's --priority, or priority's value; PrioritySet says
	// one was given.
	Priority    int
	PrioritySet bool
	Manual      bool
	NoBrowser   bool
	DeviceAuth  bool
	Yes         bool
	JSON        bool
	Compare     bool
	// Port is serve's and install-service's --port; Open is serve's --open.
	Port   int
	Open   bool
	DryRun bool
}

// DefaultPagePort is the page's loopback port.
const DefaultPagePort = 4319

const PoolUsage = `Usage (agy-pool alone shows the status and the accounts page's address):
  peeragent agy-pool add [NAME] [--priority N] [--manual] [--no-browser]
  peeragent agy-pool login NAME [--no-browser]
  peeragent agy-pool test NAME
  peeragent agy-pool status [--json]
  peeragent agy-pool plan [--json] [--compare]
  peeragent agy-pool enable|disable NAME
  peeragent agy-pool priority NAME N
  peeragent agy-pool remove NAME --yes
  peeragent agy-pool serve [--port N] [--open]
  peeragent agy-pool install-service [--port N] [--dry-run]`

const CodexPoolUsage = `Usage (codex-pool alone shows the status and the accounts page's address):
  peeragent codex-pool add [NAME] [--priority N] [--manual] [--no-browser] [--device-auth]
  peeragent codex-pool login NAME [--no-browser] [--device-auth]
  peeragent codex-pool test NAME
  peeragent codex-pool refresh [NAME]
  peeragent codex-pool status [--json]
  peeragent codex-pool plan [--json] [--compare]
  peeragent codex-pool enable|disable NAME
  peeragent codex-pool priority NAME N
  peeragent codex-pool remove NAME --yes
  peeragent codex-pool serve [--port N] [--open]
  peeragent codex-pool install-service [--port N] [--dry-run]`

const ClaudePoolUsage = `Usage:
  peeragent claude-pool status [--json]
  peeragent claude-pool install-service [--dry-run]
  peeragent claude-pool import
  peeragent claude-pool check
  peeragent claude-pool serve
  peeragent claude-pool rollback`

func parsePool(provider string, args []string) (Request, error) {
	cmdName := "agy-pool"
	usage := PoolUsage
	if provider == "codex" {
		cmdName = "codex-pool"
		usage = CodexPoolUsage
	}
	if provider == "claude" {
		cmdName, usage = "claude-pool", ClaudePoolUsage
	}
	// Alone, <pool> is its status; with --help anywhere, its usage.
	if len(args) == 0 {
		args = []string{"status"}
	}
	pool := &PoolRequest{Provider: provider, Command: args[0], Port: DefaultPagePort}
	if contains(args, "--help") || contains(args, "-h") || args[0] == "help" {
		pool.Command = "help"
		return Request{Pool: pool}, nil
	}
	var positionals []string
	allowed := map[string][]string{
		"add":             {"--priority", "--manual", "--no-browser"},
		"login":           {"--no-browser"},
		"test":            {},
		"status":          {"--json", "--text"},
		"plan":            {"--json", "--text", "--compare"},
		"enable":          {},
		"disable":         {},
		"priority":        {},
		"remove":          {"--yes"},
		"serve":           {"--port", "--open", "--no-browser"},
		"install-service": {"--port", "--dry-run"},
	}
	if provider == "codex" {
		allowed["refresh"] = nil
		allowed["add"] = append(allowed["add"], "--device-auth")
		allowed["login"] = append(allowed["login"], "--device-auth")
	}
	if provider == "claude" {
		allowed = map[string][]string{"status": {"--json", "--text"}, "import": {}, "check": {}, "serve": {}, "install-service": {"--dry-run"}, "rollback": {}}
	}
	options, known := allowed[pool.Command]
	if !known {
		return Request{}, fmt.Errorf("unknown %s command %q\n%s", cmdName, pool.Command, usage)
	}
	for i := 1; i < len(args); i++ {
		arg := args[i]
		if !strings.HasPrefix(arg, "-") || pool.Command == "priority" && len(positionals) == 1 && isInteger(arg) {
			positionals = append(positionals, arg)
			continue
		}
		if !contains(options, arg) {
			return Request{}, fmt.Errorf("%s %s does not take %s\n%s", cmdName, pool.Command, arg, usage)
		}
		switch arg {
		case "--priority":
			if i+1 >= len(args) || !isInteger(args[i+1]) {
				return Request{}, errors.New("--priority needs a whole number")
			}
			i++
			pool.Priority, _ = strconv.Atoi(args[i])
			pool.PrioritySet = true
		case "--port":
			if i+1 >= len(args) || !isInteger(args[i+1]) {
				return Request{}, errors.New("--port needs a port number")
			}
			i++
			pool.Port, _ = strconv.Atoi(args[i])
			if pool.Port < 1 || pool.Port > 65535 {
				return Request{}, errors.New("--port needs a port number from 1 to 65535")
			}
		case "--open":
			pool.Open = true
		case "--dry-run":
			pool.DryRun = true
		case "--manual":
			pool.Manual = true
		case "--no-browser":
			pool.NoBrowser = true
		case "--device-auth":
			pool.DeviceAuth = true
		case "--yes":
			pool.Yes = true
		case "--json":
			pool.JSON = true
		case "--text":
			pool.JSON = false
		case "--compare":
			pool.Compare = true
		}
	}
	want := 1
	switch pool.Command {
	case "status", "plan", "serve", "install-service", "import", "check", "rollback":
		want = 0
	case "priority":
		want = 2
	case "add", "refresh":
		want = min(len(positionals), 1)
	}
	if len(positionals) != want {
		return Request{}, fmt.Errorf("%s %s takes %d argument(s)\n%s", cmdName, pool.Command, want, usage)
	}
	if want > 0 {
		pool.Name = positionals[0]
		if !validAccountName(pool.Name) {
			return Request{}, fmt.Errorf("account name %q: use letters, digits and . _ @ + -, starting with a letter or digit", pool.Name)
		}
	}
	if pool.Command == "priority" {
		if !isInteger(positionals[1]) {
			return Request{}, fmt.Errorf("%s priority needs a whole number", cmdName)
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
