package input

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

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
	// WithResets belongs to `peeragent claude-pool open --with-resets`.
	WithResets bool
	// RenewalAction, RenewalDate, RenewalEvent, and RenewalCadence belong to
	// `peeragent claude-pool renewal set|list|remove`.
	RenewalAction  string
	RenewalDate    string
	RenewalEvent   string
	RenewalCadence string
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
  peeragent claude-pool open ACCOUNT
  peeragent claude-pool open --with-resets
  peeragent claude-pool renewal list [--json]
  peeragent claude-pool renewal set LABEL YYYY-MM-DD --renews|--ends [--monthly|--annual|--unknown]
  peeragent claude-pool renewal remove LABEL
  peeragent claude-pool install-service [--dry-run]
  peeragent claude-pool import
  peeragent claude-pool check
  peeragent claude-pool compression on|off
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
	if provider == "claude" && pool.Command == "renewal" {
		return parseClaudeRenewal(pool, args[1:])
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
		allowed = map[string][]string{"status": {"--json", "--text"}, "open": {"--with-resets"}, "renewal": {}, "import": {}, "check": {}, "compression": {}, "serve": {}, "install-service": {"--dry-run"}, "rollback": {}}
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
		case "--with-resets":
			pool.WithResets = true
		}
	}
	if provider == "claude" && pool.Command == "open" {
		if pool.WithResets {
			if len(positionals) > 0 {
				return Request{}, fmt.Errorf("claude-pool open takes either ACCOUNT or --with-resets, not both\n%s", usage)
			}
			return Request{Pool: pool}, nil
		}
		if len(positionals) != 1 {
			return Request{}, fmt.Errorf("claude-pool open takes ACCOUNT or --with-resets\n%s", usage)
		}
		pool.Name = positionals[0]
		if !validAccountName(pool.Name) || strings.Contains(pool.Name, "@") {
			return Request{}, fmt.Errorf("account label %q: choose a short label without an email address", pool.Name)
		}
		return Request{Pool: pool}, nil
	}
	if pool.Command == "compression" {
		if len(positionals) != 1 || positionals[0] != "on" && positionals[0] != "off" {
			return Request{}, fmt.Errorf("claude-pool compression takes on or off\n%s", usage)
		}
		pool.Name = positionals[0]
		return Request{Pool: pool}, nil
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

func parseClaudeRenewal(pool *PoolRequest, args []string) (Request, error) {
	if len(args) == 0 {
		pool.RenewalAction = "list"
		return Request{Pool: pool}, nil
	}
	action := args[0]
	if action == "help" {
		pool.Command = "help"
		return Request{Pool: pool}, nil
	}
	pool.RenewalAction = action
	var positionals []string
	var eventCount, cadenceCount int
	switch action {
	case "list":
		for _, arg := range args[1:] {
			switch arg {
			case "--json":
				pool.JSON = true
			case "--text":
				pool.JSON = false
			default:
				if strings.HasPrefix(arg, "-") {
					return Request{}, fmt.Errorf("claude-pool renewal list does not take %s\n%s", arg, ClaudePoolUsage)
				}
				positionals = append(positionals, arg)
			}
		}
		if len(positionals) != 0 {
			return Request{}, fmt.Errorf("claude-pool renewal list takes 0 arguments\n%s", ClaudePoolUsage)
		}
		return Request{Pool: pool, JSON: pool.JSON}, nil
	case "set":
		for _, arg := range args[1:] {
			switch arg {
			case "--renews":
				pool.RenewalEvent = "renews"
				eventCount++
			case "--ends":
				pool.RenewalEvent = "ends"
				eventCount++
			case "--monthly":
				pool.RenewalCadence = "monthly"
				cadenceCount++
			case "--annual":
				pool.RenewalCadence = "annual"
				cadenceCount++
			case "--unknown":
				pool.RenewalCadence = "unknown"
				cadenceCount++
			default:
				if strings.HasPrefix(arg, "-") {
					return Request{}, fmt.Errorf("claude-pool renewal set does not take %s\n%s", arg, ClaudePoolUsage)
				}
				positionals = append(positionals, arg)
			}
		}
		if len(positionals) != 2 {
			return Request{}, fmt.Errorf("claude-pool renewal set takes LABEL and YYYY-MM-DD\n%s", ClaudePoolUsage)
		}
		pool.Name = positionals[0]
		if !validAccountName(pool.Name) || strings.Contains(pool.Name, "@") {
			return Request{}, fmt.Errorf("account label %q: choose a short label without an email address", pool.Name)
		}
		pool.RenewalDate = positionals[1]
		if !validCalendarDate(pool.RenewalDate) {
			return Request{}, fmt.Errorf("invalid date %q: expected YYYY-MM-DD\n%s", pool.RenewalDate, ClaudePoolUsage)
		}
		if eventCount == 0 {
			return Request{}, fmt.Errorf("claude-pool renewal set requires --renews or --ends\n%s", ClaudePoolUsage)
		}
		if eventCount > 1 {
			return Request{}, fmt.Errorf("choose either --renews or --ends, not both\n%s", ClaudePoolUsage)
		}
		if cadenceCount > 1 {
			return Request{}, fmt.Errorf("choose at most one of --monthly, --annual, or --unknown\n%s", ClaudePoolUsage)
		}
		if pool.RenewalCadence == "" {
			pool.RenewalCadence = "unknown"
		}
		return Request{Pool: pool}, nil
	case "remove":
		for _, arg := range args[1:] {
			if strings.HasPrefix(arg, "-") {
				return Request{}, fmt.Errorf("claude-pool renewal remove does not take %s\n%s", arg, ClaudePoolUsage)
			}
			positionals = append(positionals, arg)
		}
		if len(positionals) != 1 {
			return Request{}, fmt.Errorf("claude-pool renewal remove takes LABEL\n%s", ClaudePoolUsage)
		}
		pool.Name = positionals[0]
		if !validAccountName(pool.Name) || strings.Contains(pool.Name, "@") {
			return Request{}, fmt.Errorf("account label %q: choose a short label without an email address", pool.Name)
		}
		return Request{Pool: pool}, nil
	default:
		return Request{}, fmt.Errorf("unknown claude-pool renewal command %q\n%s", action, ClaudePoolUsage)
	}
}

func validCalendarDate(raw string) bool {
	if len(raw) != 10 || raw[4] != '-' || raw[7] != '-' {
		return false
	}
	for i := 0; i < len(raw); i++ {
		if i == 4 || i == 7 {
			continue
		}
		if raw[i] < '0' || raw[i] > '9' {
			return false
		}
	}
	parsed, err := time.Parse("2006-01-02", raw)
	return err == nil && parsed.Format("2006-01-02") == raw
}
