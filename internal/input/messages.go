package input

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/nklisch/peeragent/internal/jobs"
)

func parseSessions(args []string) (Request, error) {
	req := Request{Sessions: true}
	for _, arg := range args {
		switch arg {
		case "--json":
			req.JSON = true
		case "--text":
			req.JSON = false
		case "-h", "--help":
			req.Help = true
		default:
			if strings.HasPrefix(arg, "-") {
				return req, fmt.Errorf("unknown sessions option %q", arg)
			}
			return req, fmt.Errorf("sessions takes no positional arguments (got %q)", arg)
		}
	}
	return req, nil
}

func parseMessage(args []string, getwd func() (string, error)) (Request, error) {
	req := Request{MessageCommand: args[0]}
	rest := args[1:]

	var positionals []string
	var afterDash []string
	promptFile := ""
	firstArgIsJobID := len(rest) > 0 && !strings.HasPrefix(rest[0], "-") && jobs.ValidateID(rest[0]) == nil

	for i := 0; i < len(rest); i++ {
		arg := rest[i]
		if arg == "--" {
			afterDash = append(afterDash, rest[i+1:]...)
			break
		}
		if req.MessageCommand == "messages" && (arg == "--json" || arg == "--text") {
			req.JSON = arg == "--json"
			continue
		}
		takesValue := false
		switch arg {
		case "--cwd":
			takesValue = req.MessageCommand == "tell" || req.MessageCommand == "messages"
		case "--prompt-file":
			takesValue = req.MessageCommand == "tell" || req.MessageCommand == "say"
		case "--to":
			takesValue = req.MessageCommand == "say"
		case "--as":
			takesValue = req.MessageCommand == "say" || req.MessageCommand == "tell" || req.MessageCommand == "inbox" || req.MessageCommand == "messages"
		}
		if takesValue {
			if i+1 >= len(rest) || strings.TrimSpace(rest[i+1]) == "" || strings.HasPrefix(rest[i+1], "-") {
				return req, fmt.Errorf("%s requires a non-empty value", arg)
			}
			i++
			val := rest[i]
			switch arg {
			case "--cwd":
				req.CWD = val
			case "--prompt-file":
				promptFile = val
			case "--to":
				req.MessageTo = strings.TrimSpace(val)
			case "--as":
				req.MessageAs = strings.TrimSpace(val)
			}
			continue
		}
		if strings.HasPrefix(arg, "-") {
			return req, fmt.Errorf("unknown messaging option %q; use -- before literal text beginning with a dash", arg)
		}
		positionals = append(positionals, arg)
	}

	if req.MessageAs != "" {
		if err := jobs.ValidateAgentName(req.MessageAs); err != nil {
			return req, err
		}
	}

	var text []string
	switch req.MessageCommand {
	case "tell":
		if req.MessageAs != "" {
			if req.CWD != "" {
				return req, fmt.Errorf("--cwd cannot be combined with --as")
			}
			if firstArgIsJobID {
				return req, fmt.Errorf("tell takes either a job id or --as <name>, not both")
			}
			text = append(positionals, afterDash...)
		} else {
			if len(positionals) == 0 {
				return req, fmt.Errorf("tell requires a job id or --as <name>")
			}
			req.MessageJobID = positionals[0]
			if err := jobs.ValidateID(req.MessageJobID); err != nil {
				return req, err
			}
			text = append(positionals[1:], afterDash...)
		}
	case "messages":
		if req.MessageAs != "" {
			if req.CWD != "" {
				return req, fmt.Errorf("--cwd cannot be combined with --as")
			}
			if len(positionals) != 0 || len(afterDash) != 0 {
				return req, fmt.Errorf("messages takes no message text")
			}
		} else {
			if len(positionals) == 0 {
				return req, fmt.Errorf("messages requires a job id or --as <name>")
			}
			req.MessageJobID = positionals[0]
			if err := jobs.ValidateID(req.MessageJobID); err != nil {
				return req, err
			}
			if len(positionals) > 1 || len(afterDash) != 0 {
				return req, fmt.Errorf("messages takes no message text")
			}
		}
	case "inbox":
		if len(positionals) != 0 || len(afterDash) != 0 {
			return req, fmt.Errorf("inbox takes no message text")
		}
	case "say":
		if req.MessageAs != "" && req.MessageTo == "" {
			return req, fmt.Errorf("say --as requires --to <session>")
		}
		text = append(positionals, afterDash...)
	}

	req.TaskText = strings.Join(text, " ")
	if promptFile != "" {
		content, err := os.ReadFile(promptFile)
		if err != nil {
			return req, fmt.Errorf("read prompt file: %w", err)
		}
		parts := []string{}
		for _, part := range []string{req.TaskText, string(content)} {
			if trimmed := strings.TrimSpace(part); trimmed != "" {
				parts = append(parts, trimmed)
			}
		}
		req.TaskText = strings.Join(parts, "\n\n")
	}

	if req.MessageCommand == "tell" && strings.TrimSpace(req.TaskText) == "" {
		return req, fmt.Errorf("tell requires message text")
	}

	if (req.MessageCommand == "tell" || req.MessageCommand == "messages") && req.MessageAs == "" {
		if req.CWD == "" {
			cwd, err := jobs.LookupJob(req.MessageJobID)
			if err != nil {
				return req, fmt.Errorf("lookup working directory (use --cwd to override): %w", err)
			}
			req.CWD = cwd
		}
		if req.CWD == "" {
			cwd, err := getwd()
			if err != nil {
				return req, err
			}
			req.CWD = cwd
		}
		cwd, err := filepath.Abs(req.CWD)
		if err != nil {
			return req, err
		}
		req.CWD = cwd
	}
	return req, nil
}
