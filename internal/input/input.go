package input

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/nklisch/peeragent/internal/agent"
	"github.com/nklisch/peeragent/internal/jobs"
)

// LaunchNeedsAgentAndModel is the refusal for a new job that leaves its agent or model to a default.
const LaunchNeedsAgentAndModel = "a new job names both --agent and --model; there is no default. Choices: " +
	"--agent codex --model astra|luna|terra|sol; --agent gemini --model neon|carbon|opus-5.5; " +
	"--agent claude --model fable|sonnet|opus|haiku; --agent zai --model glm-5.2. " +
	"A --resume keeps the earlier job's agent and model."

// ResumeSessionNotFound begins the refusal for a resume whose earlier job is
// not found and that does not name both its agent and model.
const ResumeSessionNotFound = "no earlier job was found for session "

const ValidOptions = "--agent --key --returns --async --sandbox --full-access --worktree --effort --model --profile --account --resume --if-idle --allow-concurrent-session --keep-terminal-env --no-preamble --cwd --prompt-file --json --text --status --result --wait --wait-any --cancel --retry-capacity --capacity-backoff --jobs --all --version --help -h"

type JobReference struct {
	JobID string
	CWD   string
}

type Request struct {
	Image                  *jobs.ImageSpec
	Jobs                   bool
	All                    bool
	Version                bool
	Sessions               bool
	MessageCommand         string
	MessageJobID           string
	MessageTo              string
	MessageAs              string
	Pool                   *PoolRequest
	NoPreamble             bool
	KeepTerminalEnv        bool
	AllowConcurrentSession bool
	IfIdle                 bool
	StatusJobs             []JobReference
	WaitAnyJobs            []JobReference
	RetryCapacity          int
	CapacityBackoff        time.Duration
	TaskText               string
	NewAssignment          bool
	TextFlagHint           bool
	CWD                    string
	JSON                   bool
	Agent                  string
	FullAccess             bool
	Worktree               bool
	Profile                string
	Account                string
	ResumeAccount          string
	Effort                 string
	Model                  string
	InheritEffort          bool
	InheritModel           bool
	Resume                 string
	Async                  bool
	JobRunID               string
	// JobRunAttempt is the launch attempt the worker registers under.
	JobRunAttempt string
	// FollowJobID runs the per-job follower user service (--follow-job).
	FollowJobID string
	// FollowParked runs the shared follower user service (--follow-parked).
	FollowParked bool
	StatusJobID  string
	ResultJobID  string
	WaitJobID    string
	CancelJobID  string
	Help         bool
	// Key and Returns ride a launch: the caller's key for this turn, and the
	// kind of report the turn hands back with finish --report.
	Key     string
	Returns string
	// Turn is a turn command: job, list, park, finish or wait.
	Turn *TurnRequest
}

func Parse(args []string, stdin io.Reader, getwd func() (string, error)) (Request, error) {
	if len(args) > 0 && args[0] == "sessions" {
		return parseSessions(args[1:])
	}
	if len(args) > 0 && (args[0] == "say" || args[0] == "tell" || args[0] == "inbox" || args[0] == "messages") {
		return parseMessage(args, getwd)
	}
	if len(args) > 0 && turnCommands[args[0]] {
		return parseTurn(args, getwd)
	}
	if len(args) > 0 && args[0] == "agy-pool" {
		return parsePool("agy", args[1:])
	}
	if len(args) > 0 && args[0] == "codex-pool" {
		return parsePool("codex", args[1:])
	}
	if len(args) > 0 && args[0] == "claude-pool" {
		return parsePool("claude", args[1:])
	}
	parsed, err := parseArgs(args)
	if err != nil {
		return Request{}, err
	}

	if parsed.help || parsed.version {
		return Request{Help: parsed.help, Version: parsed.version, JSON: parsed.json}, nil
	}
	if parsed.jobs {
		cwd := parsed.cwd
		if cwd == "" {
			cwd, err = getwd()
			if err != nil {
				return Request{}, err
			}
		}
		cwd, err = filepath.Abs(cwd)
		if err != nil {
			return Request{}, err
		}
		return Request{Jobs: true, All: parsed.all, CWD: cwd, JSON: parsed.json}, nil
	}
	if err := normalizeJobIDs(&parsed); err != nil {
		return Request{}, err
	}

	if parsed.resume != "" && parsed.jobRunID == "" {
		if err := parsed.resolveResume(getwd); err != nil {
			return Request{}, err
		}
	}
	if parsed.cwd == "" && len(parsed.statusIDs) <= 1 && len(parsed.waitAnyIDs) == 0 {
		id := ""
		for _, candidate := range []string{parsed.jobRunID, parsed.followJobID, parsed.statusJobID, parsed.resultJobID, parsed.waitJobID, parsed.cancelJobID} {
			if candidate != "" {
				id = candidate
				break
			}
		}
		var cwd string
		var lookupErr error
		if id != "" {
			cwd, lookupErr = jobs.LookupJob(id)
		} else if parsed.resume != "" {
			cwd, lookupErr = jobs.LookupSession(parsed.agent, parsed.resume)
		}
		if lookupErr != nil {
			return Request{}, fmt.Errorf("lookup working directory (use --cwd to override): %w", lookupErr)
		}
		parsed.cwd = cwd
	}
	parts := make([]string, 0, 3)
	if joinedArgs := strings.TrimSpace(strings.Join(parsed.positionals, " ")); joinedArgs != "" {
		parts = append(parts, joinedArgs)
	}

	inlineParts := len(parts)
	if parsed.promptFile != "" {
		content, err := os.ReadFile(parsed.promptFile)
		if err != nil {
			return Request{}, fmt.Errorf("read prompt file: %w", err)
		}
		if text := strings.TrimSpace(string(content)); text != "" {
			parts = append(parts, text)
		}
	}

	if shouldReadStdin(stdin, parsed) {
		content, err := io.ReadAll(stdin)
		if err != nil {
			return Request{}, fmt.Errorf("read stdin: %w", err)
		}
		if text := strings.TrimSpace(string(content)); text != "" {
			parts = append(parts, text)
		}
	}

	taskText := strings.Join(parts, "\n\n")
	controlRequest := len(parsed.statusIDs) > 0 || len(parsed.waitAnyIDs) > 0 || parsed.statusJobID != "" || parsed.resultJobID != "" ||
		parsed.waitJobID != "" || parsed.cancelJobID != "" || parsed.jobRunID != "" || parsed.followJobID != "" || parsed.followParked
	// A mistyped control command must not launch an editing agent in a worktree.
	// Explicit task delimiters and prompt files disambiguate legitimate prose.
	if !controlRequest && !parsed.literalTask && parsed.promptFile == "" {
		words := strings.Fields(taskText)
		if len(words) == 1 && jobs.ValidateID(words[0]) == nil {
			return Request{}, fmt.Errorf("unknown command %s; real commands: %s; use -- before ambiguous task text", words[0], RealCommands)
		}
		if len(words) >= 2 && commandWord.MatchString(words[0]) && jobs.ValidateID(words[1]) == nil {
			return Request{}, fmt.Errorf("unknown command %s; real commands: %s; use -- before ambiguous task text", words[0], RealCommands)
		}
	}
	// A new job names its agent and model: a launch that left either to a default ran silently on the wrong model
	// (the default agent's own). A resume keeps the job's recorded ones, and a control names no target.
	if !controlRequest && parsed.resume == "" && (!parsed.agentGiven || strings.TrimSpace(parsed.model) == "") {
		return Request{}, errors.New(LaunchNeedsAgentAndModel)
	}
	if parsed.ifIdle && parsed.resume == "" {
		return Request{}, errors.New("--if-idle goes with --resume: a new conversation has no other turn")
	}
	delegation := Delegation{
		NoPreamble:      parsed.noPreamble,
		KeepTerminalEnv: parsed.keepTerminalEnv,
		TaskText:        taskText,
		CWD:             parsed.cwd,
		Agent:           parsed.agent,
		FullAccess:      !parsed.sandbox,
		Profile:         parsed.profile,
		Account:         parsed.account,
		Effort:          parsed.effort,
		Model:           parsed.model,
		Resume:          parsed.resume,
		Key:             parsed.key,
		Returns:         parsed.returns,
	}
	if controlRequest && strings.TrimSpace(delegation.TaskText) == "" {
		// Control operations have no delegation task, but still pass their
		// target options through the canonical validator so malformed options
		// cannot be accepted only because no target will run in this process.
		delegation.TaskText = "control operation"
	}
	delegation, err = NormalizeDelegation(delegation, getwd)
	if err != nil {
		return Request{}, err
	}
	if controlRequest {
		delegation.TaskText = ""
	}
	if parsed.cancelJobID != "" {
		delegation.TaskText = strings.TrimSpace(taskText) // why it is canceled
	}

	return Request{
		NoPreamble:             delegation.NoPreamble,
		KeepTerminalEnv:        delegation.KeepTerminalEnv,
		AllowConcurrentSession: parsed.allowConcurrentSession,
		IfIdle:                 parsed.ifIdle,
		StatusJobs:             parsed.statusJobs,
		WaitAnyJobs:            parsed.waitAnyJobs,
		RetryCapacity:          parsed.retryCapacity,
		CapacityBackoff:        parsed.capacityBackoff,
		TaskText:               delegation.TaskText,
		NewAssignment:          len(parts) > inlineParts,
		TextFlagHint:           parsed.textFlagArgument && len(parsed.positionals) == 1 && !parsed.literalTask && parsed.promptFile == "" && !controlRequest,
		CWD:                    delegation.CWD,
		JSON:                   parsed.json,
		Agent:                  delegation.Agent,
		FullAccess:             delegation.FullAccess,
		Worktree:               parsed.worktree,
		Profile:                delegation.Profile,
		Account:                delegation.Account,
		Effort:                 delegation.Effort,
		Model:                  delegation.Model,
		InheritEffort:          delegation.InheritEffort,
		InheritModel:           delegation.InheritModel,
		Resume:                 delegation.Resume,
		ResumeAccount:          parsed.resumeAccount,
		Async:                  parsed.async,
		JobRunID:               parsed.jobRunID,
		JobRunAttempt:          parsed.jobRunAttempt,
		FollowJobID:            parsed.followJobID,
		FollowParked:           parsed.followParked,
		StatusJobID:            parsed.statusJobID,
		ResultJobID:            parsed.resultJobID,
		WaitJobID:              parsed.waitJobID,
		CancelJobID:            parsed.cancelJobID,
		Key:                    delegation.Key,
		Returns:                delegation.Returns,
	}, nil
}

func normalizeJobIDs(parsed *parsedArgs) error {
	for _, group := range []struct {
		ids  []string
		refs *[]JobReference
	}{
		{parsed.statusIDs, &parsed.statusJobs}, {parsed.waitAnyIDs, &parsed.waitAnyJobs},
	} {
		for _, raw := range group.ids {
			id, cwd, explicit := strings.Cut(raw, "@")
			id = strings.TrimSpace(id)
			if err := jobs.ValidateID(id); err != nil {
				return err
			}
			if explicit && strings.TrimSpace(cwd) == "" {
				return errors.New("job-id@directory requires a non-empty directory")
			}
			if !explicit {
				cwd = parsed.cwd
			}
			if cwd != "" {
				absolute, err := filepath.Abs(cwd)
				if err != nil {
					return err
				}
				cwd = absolute
			}
			*group.refs = append(*group.refs, JobReference{JobID: id, CWD: cwd})
		}
	}
	if len(parsed.statusJobs) == 1 {
		parsed.statusJobID = parsed.statusJobs[0].JobID
		if parsed.statusJobs[0].CWD != "" {
			parsed.cwd = parsed.statusJobs[0].CWD
		}
	}

	for _, field := range []struct {
		name  string
		value *string
	}{
		{name: "--job-run", value: &parsed.jobRunID},
		{name: "--follow-job", value: &parsed.followJobID},
		{name: "--status", value: &parsed.statusJobID},
		{name: "--result", value: &parsed.resultJobID},
		{name: "--wait", value: &parsed.waitJobID},
		{name: "--cancel", value: &parsed.cancelJobID},
	} {
		if *field.value == "" {
			continue
		}
		id := strings.TrimSpace(*field.value)
		if id == "" {
			return fmt.Errorf("%s requires a valid job id", field.name)
		}
		if err := jobs.ValidateID(id); err != nil {
			return fmt.Errorf("%s: %w", field.name, err)
		}
		*field.value = id
	}
	return nil
}

func shouldReadStdin(stdin io.Reader, parsed parsedArgs) bool {
	if stdin == nil || isInteractiveTTY(stdin) || len(parsed.statusIDs) > 0 || len(parsed.waitAnyIDs) > 0 {
		return false
	}
	if _, ok := stdin.(*os.File); !ok {
		return true
	}
	return len(parsed.positionals) == 0 &&
		parsed.promptFile == "" &&
		parsed.jobRunID == "" &&
		parsed.followJobID == "" &&
		!parsed.followParked &&
		parsed.statusJobID == "" &&
		parsed.resultJobID == "" &&
		parsed.waitJobID == "" &&
		parsed.cancelJobID == ""
}

func isInteractiveTTY(stdin io.Reader) bool {
	file, ok := stdin.(*os.File)
	if !ok {
		return false
	}
	info, err := file.Stat()
	if err != nil {
		return false
	}
	return info.Mode()&os.ModeCharDevice != 0
}

const RealCommands = "job, list, park, finish, wait, sessions, say, tell, inbox, messages, agy-pool, codex-pool, claude-pool; controls: --jobs, --status, --result, --wait, --wait-any, --cancel"

var commandWord = regexp.MustCompile(`^[a-z][a-z-]*$`)

type parsedArgs struct {
	resumeAccount           string
	agentGiven              bool
	textFlagArgument        bool
	literalTask             bool
	jobs, all, version      bool
	noPreamble              bool
	keepTerminalEnv         bool
	allowConcurrentSession  bool
	ifIdle                  bool
	statusIDs, waitAnyIDs   []string
	statusJobs, waitAnyJobs []JobReference
	retryCapacity           int
	capacityBackoff         time.Duration
	backoffSet              bool
	retrySet                bool
	cwd                     string
	promptFile              string
	json                    bool
	agent                   string
	sandbox                 bool
	fullAccess              bool
	worktree                bool
	profile                 string
	account                 string
	effort                  string
	model                   string
	resume                  string
	async                   bool
	jobRunID                string
	jobRunAttempt           string
	followJobID             string
	followParked            bool
	statusJobID             string
	resultJobID             string
	waitJobID               string
	cancelJobID             string
	help                    bool
	positionals             []string
	key                     string
	returns                 string
}

func parseArgs(args []string) (parsedArgs, error) {
	parsed := parsedArgs{json: true, agent: string(agent.DefaultID()), capacityBackoff: 10 * time.Minute}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			parsed.literalTask = len(parsed.positionals) == 0
			parsed.positionals = append(parsed.positionals, args[i+1:]...)
			break
		}
		switch arg {
		case "--cwd", "--prompt-file", "--agent", "--profile", "--account", "--effort", "--model", "--resume", "--job-run", "--job-attempt", "--follow-job", "--status", "--result", "--wait", "--wait-any", "--cancel", "--retry-capacity", "--capacity-backoff", "--key", "--returns":
			if i+1 >= len(args) || strings.TrimSpace(args[i+1]) == "" || strings.HasPrefix(args[i+1], "-") {
				return parsedArgs{}, fmt.Errorf("%s requires a non-empty value", arg)
			}
		}
		switch arg {
		case "--jobs":
			parsed.jobs = true
		case "--all":
			parsed.all = true
		case "--version":
			parsed.version = true
		case "--retry-capacity":
			i++
			n, err := strconv.Atoi(args[i])
			if err != nil || n < 0 {
				return parsedArgs{}, errors.New("--retry-capacity requires a non-negative integer")
			}
			parsed.retryCapacity = n
			parsed.retrySet = true
		case "--capacity-backoff":
			i++
			d, err := time.ParseDuration(args[i])
			if err != nil || d <= 0 {
				return parsedArgs{}, errors.New("--capacity-backoff requires a positive duration, e.g. 10m")
			}
			parsed.capacityBackoff = d
			parsed.backoffSet = true
		case "--cwd":
			i++
			parsed.cwd = args[i]
		case "--prompt-file":
			i++
			parsed.promptFile = args[i]
		case "--json":
			parsed.json = true
		case "--text":
			parsed.json = false
			if i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
				parsed.textFlagArgument = true
			}
		case "--agent":
			i++
			agent, err := normalizeAgent(args[i])
			if err != nil {
				return parsedArgs{}, err
			}
			parsed.agent = agent
			parsed.agentGiven = true
		case "--sandbox":
			parsed.sandbox = true
		case "--full-access":
			parsed.fullAccess = true
		case "--worktree":
			parsed.worktree = true
		case "--profile":
			i++
			parsed.profile = args[i]
		case "--account":
			i++
			parsed.account = strings.TrimSpace(args[i])
		case "--effort":
			i++
			parsed.effort = args[i]
		case "--model":
			i++
			parsed.model = args[i]
		case "--resume":
			i++
			parsed.resume = strings.TrimSpace(args[i])
		case "--key":
			i++
			parsed.key = args[i]
		case "--returns":
			i++
			parsed.returns = strings.TrimSpace(args[i])
		case "--no-preamble":
			parsed.noPreamble = true
		case "--keep-terminal-env":
			parsed.keepTerminalEnv = true
		case "--allow-concurrent-session":
			parsed.allowConcurrentSession = true
		case "--if-idle":
			parsed.ifIdle = true
		case "--async":
			parsed.async = true
		case "--job-run":
			i++
			parsed.jobRunID = args[i]
		case "--job-attempt":
			i++
			parsed.jobRunAttempt = strings.TrimSpace(args[i])
		case "--follow-job":
			i++
			parsed.followJobID = args[i]
		case "--follow-parked":
			parsed.followParked = true
		case "--status", "--wait-any":
			var ids []string
			for i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
				// Single --status historically ignores trailing task text. Only
				// consume additional job references, retaining that behavior.
				if arg == "--status" && len(ids) > 0 {
					id, _, _ := strings.Cut(args[i+1], "@")
					if jobs.ValidateID(strings.TrimSpace(id)) != nil {
						break
					}
				}
				i++
				ids = append(ids, args[i])
			}
			if arg == "--status" {
				parsed.statusIDs = append(parsed.statusIDs, ids...)
			} else {
				parsed.waitAnyIDs = append(parsed.waitAnyIDs, ids...)
			}
		case "--result":
			i++
			parsed.resultJobID = args[i]
		case "--wait":
			i++
			parsed.waitJobID = args[i]
		case "--cancel":
			i++
			parsed.cancelJobID = args[i]
		case "--help", "-h":
			parsed.help = true
		default:
			if strings.HasPrefix(arg, "-") {
				return parsedArgs{}, fmt.Errorf("unknown option %q; valid options: %s; use -- before task text beginning with a dash", arg, ValidOptions)
			}
			parsed.positionals = append(parsed.positionals, arg)
		}
	}
	if parsed.help {
		return parsed, nil
	}
	if parsed.all && !parsed.jobs {
		return parsedArgs{}, errors.New("--all requires --jobs")
	}
	if parsed.jobs || parsed.version {
		if parsed.jobs && parsed.version || len(parsed.positionals) > 0 || parsed.promptFile != "" || parsed.resume != "" {
			return parsedArgs{}, errors.New("--jobs and --version cannot be combined with each other or a task")
		}
	}
	if parsed.jobs || parsed.version || len(parsed.waitAnyIDs) > 0 || len(parsed.statusIDs) > 0 {
		controls := 0
		for _, set := range []bool{parsed.jobs, parsed.version, len(parsed.waitAnyIDs) > 0, len(parsed.statusIDs) > 0, parsed.waitJobID != "", parsed.resultJobID != "", parsed.cancelJobID != "", parsed.jobRunID != "", parsed.followJobID != "", parsed.async} {
			if set {
				controls++
			}
		}
		if controls > 1 {
			return parsedArgs{}, errors.New("job controls cannot be combined")
		}
	}
	if (parsed.retrySet || parsed.backoffSet) && (!parsed.async || parsed.jobs || parsed.version || parsed.agent != "codex" || parsed.jobRunID != "" || parsed.followJobID != "" || len(parsed.statusIDs) > 0 || len(parsed.waitAnyIDs) > 0 || parsed.statusJobID != "" || parsed.waitJobID != "" || parsed.resultJobID != "" || parsed.cancelJobID != "") {
		return parsedArgs{}, errors.New("capacity retry options require an async Codex launch; add --async (also with --resume), use --agent codex, and omit job-control options")
	}
	if parsed.sandbox && parsed.fullAccess {
		return parsedArgs{}, errors.New("--sandbox cannot be combined with --full-access")
	}
	if parsed.sandbox && parsed.worktree {
		return parsedArgs{}, errors.New("--sandbox cannot be combined with --worktree")
	}
	return parsed, nil
}

func normalizeAgent(raw string) (string, error) {
	canonical, ok := agent.Normalize(raw)
	if !ok {
		return "", errors.New("--agent must be codex, gemini, claude, or zai")
	}
	return string(canonical), nil
}

// Each Codex model owns its aliases and default effort together.
var codexModels = map[string]struct {
	aliases []string
	effort  string
}{
	"gpt-6.3-astra": {[]string{"astra", "gpt6.3-astra"}, "high"},
	"gpt-6.2-astra": {[]string{"gpt6.2-astra"}, "high"},
	"gpt-6-astra":   {[]string{"gpt6-astra"}, "high"},
	"gpt-6-luna":    {[]string{"luna", "gpt6-luna"}, "xhigh"},
	"gpt-5.6-luna":  {[]string{"gpt5.6-luna"}, "xhigh"},
	"gpt-6.1-terra": {[]string{"terra", "gpt6.1-terra"}, "xhigh"},
	"gpt-5.6-terra": {[]string{"gpt5.6-terra"}, "xhigh"},
	"gpt-6.2-sol":   {[]string{"sol", "gpt6.2-sol"}, "high"},
	"gpt-6.1-sol":   {[]string{"gpt6.1-sol"}, "high"},
	"gpt-6-sol":     {[]string{"gpt6-sol"}, "high"},
	"gpt-5.6-sol":   {[]string{"gpt5.6-sol"}, "high"},
}

// Each Gemini model owns its aliases, supported efforts, and default effort.
var geminiModels = map[string]struct {
	aliases []string
	efforts []string
	effort  string
}{
	"gemini-4-neon":   {[]string{"neon"}, []string{"low", "medium", "high", "xhigh"}, "high"},
	"gemini-4-carbon": {[]string{"carbon"}, []string{"low", "medium", "high"}, "high"},
	// Antigravity also serves Claude Opus 5.5 on the same subscription; agy takes
	// the base id with --effort and offers no xhigh for it. Bare "opus" means the
	// current Opus everywhere, so this older one is named by its version until
	// Antigravity serves the current one.
	"claude-opus-5-5": {[]string{"opus-5.5", "claude-opus-5.5"}, []string{"low", "medium", "high"}, "high"},
}

func normalizeEffort(agent, model, effort string) (string, error) {
	effort = strings.ToLower(strings.TrimSpace(effort))
	switch agent {
	case "codex":
		if effort == "" {
			if spec, ok := codexModels[model]; ok {
				return spec.effort, nil
			}
			return "high", nil
		}
		switch effort {
		case "low", "medium", "high", "xhigh":
			return effort, nil
		default:
			return "", errors.New("--effort for codex must be low, medium, high, or xhigh")
		}
	case "claude":
		if effort == "" {
			return "xhigh", nil
		}
		switch effort {
		case "medium", "high", "xhigh":
			return effort, nil
		default:
			return "", errors.New("--effort for claude must be medium, high or xhigh")
		}
	case "zai":
		if effort == "" {
			return "high", nil
		}
		switch effort {
		case "medium", "high", "xhigh":
			return effort, nil
		default:
			return "", errors.New("--effort for zai must be medium, high, or xhigh")
		}
	case "gemini":
		spec, ok := geminiModels[model]
		if !ok {
			spec = geminiModels["gemini-4-neon"]
		}
		if effort == "" {
			return spec.effort, nil
		}
		for _, allowed := range spec.efforts {
			if effort == allowed {
				return effort, nil
			}
		}
		return "", fmt.Errorf("--effort for %s must be %s", model, strings.Join(spec.efforts, ", "))
	default:
		return "", errors.New("--effort is supported only for codex, gemini, claude, or zai")
	}
}

func normalizeModel(agent string, model string) (string, error) {
	model = strings.ToLower(strings.TrimSpace(model))
	if model == "" {
		switch agent {
		case "gemini":
			return "gemini-4-neon", nil
		case "zai":
			return "glm-5.2", nil
		default:
			return "", nil
		}
	}
	switch agent {
	case "codex":
		for canonical, spec := range codexModels {
			if model == canonical {
				return canonical, nil
			}
			for _, alias := range spec.aliases {
				if model == alias {
					return canonical, nil
				}
			}
		}
		return "", errors.New("--model for codex must be astra, luna, terra, sol, gpt-6.3-astra, gpt-6.2-<astra|sol>, gpt-6.1-<sol|terra>, or a supported gpt-6-<astra|luna|sol> or gpt-5.6-<luna|terra|sol> model id")
	case "claude":
		switch model {
		case "fable", "sonnet", "opus", "haiku":
			return model, nil
		default:
			return "", errors.New("--model for claude must be fable, sonnet, opus, or haiku")
		}
	case "gemini":
		if model == "opus" {
			return "", errors.New("--model opus means the current Opus, which Antigravity does not serve: use --agent claude --model opus, or name Antigravity's older one with --agent gemini --model opus-5.5")
		}
		for canonical, spec := range geminiModels {
			if model == canonical {
				return canonical, nil
			}
			for _, alias := range spec.aliases {
				if model == alias {
					return canonical, nil
				}
			}
		}
		return "", errors.New("--model for gemini must be neon (gemini-4-neon), carbon (gemini-4-carbon), or opus-5.5 (claude-opus-5-5)")
	case "zai":
		switch model {
		case "glm", "glm-5.2", "glm5.2", "zai/glm-5.2", "z.ai/glm-5.2":
			return "glm-5.2", nil
		default:
			return "", errors.New("--model for zai is fixed to glm-5.2")
		}
	default:
		return "", errors.New("--model is supported only for codex, claude, gemini, or zai")
	}
}
