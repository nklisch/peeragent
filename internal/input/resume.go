package input

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/nklisch/peeragent/internal/agent"
	"github.com/nklisch/peeragent/internal/jobs"
)

func unknownResume(id string) error {
	return fmt.Errorf("unknown --resume %q: expected a peeragent job ID or a known agent session ID", id)
}

func (p *parsedArgs) resolveResume(getwd func() (string, error)) error {
	cwd := ""
	if p.cwd != "" {
		absolute, err := filepath.Abs(p.cwd)
		if err != nil {
			return err
		}
		cwd = absolute
	}
	// A previous bad launch may itself have indexed a job ID as a session.
	// Never fall through to session lookup for a peeragent ID.
	if jobs.ValidateID(p.resume) == nil {
		return p.resumeJob(cwd, getwd)
	}
	names := []string{p.agent}
	if !p.agentGiven {
		names = nil
		for _, definition := range agent.Definitions() {
			names = append(names, string(definition.ID))
		}
	}
	found, err := jobs.SessionAgents(p.resume, cwd, names)
	if err != nil {
		return fmt.Errorf("lookup session %s: %w", p.resume, err)
	}
	switch len(found) {
	case 0:
		return unknownResume(p.resume)
	case 1:
		p.agent = found[0]
		return nil
	default:
		return fmt.Errorf("session %s has earlier jobs under %s; name the agent with --agent", p.resume, strings.Join(found, " and "))
	}
}

func (p *parsedArgs) resumeJob(cwd string, getwd func() (string, error)) error {
	id := p.resume
	entry, indexed, err := jobs.ReadIndexedJob(id)
	if err != nil {
		return fmt.Errorf("lookup resume job %s: %w", id, err)
	}
	// --cwd selects the destination, which can differ from the job's directory.
	if entry.CWD != "" {
		cwd = entry.CWD
	}
	if cwd == "" {
		cwd, err = getwd()
		if err != nil {
			return err
		}
	}
	job, err := jobs.NewStore(cwd).Load(id)
	switch {
	case err == nil:
		entry = jobs.JobIndexEntry(job)
	case !os.IsNotExist(err):
		return fmt.Errorf("load resume job %s: %w", id, err)
	case !indexed:
		return unknownResume(id)
	}
	if strings.TrimSpace(entry.AgentSession) == "" || jobs.ValidateID(entry.AgentSession) == nil || entry.Agent == "" {
		return fmt.Errorf("job %s has no usable agent session ID to resume", id)
	}
	if p.agentGiven && p.agent != entry.Agent {
		return fmt.Errorf("--agent %q conflicts with job %s (agent %s)", p.agent, id, entry.Agent)
	}
	if p.model != "" {
		model, err := normalizeModel(entry.Agent, p.model)
		if err != nil {
			return err
		}
		recorded, err := normalizeModel(entry.Agent, entry.Model)
		if err != nil {
			return err
		}
		if model != recorded {
			return fmt.Errorf("--model %q conflicts with job %s (model %s)", p.model, id, entry.Model)
		}
	}
	p.resume, p.agent, p.model, p.resumeAccount = entry.AgentSession, entry.Agent, entry.Model, entry.SessionAccount
	if p.cwd == "" {
		p.cwd = entry.CWD
	}
	return nil
}
