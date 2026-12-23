package poolpage

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"time"

	"github.com/nklisch/peeragent/internal/accountpool"
	"github.com/nklisch/peeragent/internal/browserprofile"
	"github.com/nklisch/peeragent/internal/claudepool"
	"github.com/nklisch/peeragent/internal/jobs"
)

func (s *Server) claudeAccount(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Priority *int   `json:"priority"`
		Window   string `json:"window"`
		Limit    *int   `json:"limit"`
		// Saved limit resets, noted by hand.
		ID        string    `json:"id"`
		Used      *bool     `json:"used"`
		Refills   string    `json:"refills"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	if err := decode(r, &req); err != nil {
		writeError(w, 400, err)
		return
	}
	name, action := r.PathValue("name"), r.PathValue("action")
	store := s.opts.ClaudeStore
	var said string
	var err error
	switch action {
	case "add", "login":
		err = store.Login(r.Context(), name, action == "add")
	case "mark-canceled":
		err = store.MarkCanceled(name)
		said = "Subscription hidden locally. Billing is unchanged"
	case "enable", "disable":
		_, err = store.SetEnabled(name, action == "enable")
	case "priority":
		if req.Priority == nil {
			err = errors.New("choose a priority")
		} else {
			_, err = store.SetPriority(name, *req.Priority)
		}
	case "route":
		err = store.TakeOver(name, req.Window)
	case "limit":
		if req.Limit == nil {
			err = errors.New("choose a limit")
		} else {
			err = store.Limit(name, req.Window, *req.Limit)
		}
	case "reset-used":
		if req.Used == nil {
			err = errors.New("say whether it was used")
		} else {
			err = store.MarkResetUsed(name, req.ID, *req.Used, time.Now().UTC())
		}
	case "reset-note":
		err = store.NoteReset(name, req.Refills, req.ExpiresAt, time.Now().UTC())
	case "reset-none":
		err = store.NoteNoResets(name, time.Now().UTC())
	case "reset-kept":
		err = store.KeepReset(name, time.Now().UTC())
	case "refresh":
		said, err = s.refreshAccount(r.Context(), s.claudeProbes, name, func(ctx context.Context, name string) (string, error) {
			if err := store.Refresh(ctx, name); err != nil {
				return "", err
			}
			return "Usage refreshed", nil
		})
	case "open":
		var target claudepool.OpenTarget
		if s.opts.ClaudeOpen != nil {
			target, err = s.opts.ClaudeOpen(name)
		} else {
			var proc *browserprofile.Process
			target, proc, err = store.OpenAccount(name, claudepool.OpenOptions{})
			if err == nil {
				proc.Detach()
			}
		}
		if err == nil {
			said = "Opened claude.ai in its own browser window for " + target.Name
		}
	default:
		http.NotFound(w, r)
		return
	}
	if err != nil {
		status := http.StatusBadRequest
		if action == "refresh" || action == "open" {
			status = http.StatusConflict
		}
		writeError(w, status, err)
		return
	}
	if said != "" {
		writeJSON(w, http.StatusOK, map[string]string{"message": said})
		return
	}
	writeJSON(w, http.StatusOK, struct{}{})
}

type recentJob struct {
	ID     string      `json:"id"`
	At     time.Time   `json:"at"`
	Model  string      `json:"model"`
	Status jobs.Status `json:"status"`
}

// Read the larger logs only for an expanded account. Never send the job
// index itself (it also contains session identifiers and task summaries).
func (s *Server) detail(w http.ResponseWriter, r *http.Request) {
	name, provider := r.PathValue("name"), r.PathValue("provider")
	var history func(string) ([]accountpool.QuotaHistoryEntry, error)
	agent := provider
	switch provider {
	case "agy":
		history = s.opts.Store.RecentHistory
		agent = "gemini"
	case "codex":
		if s.opts.CodexStore != nil {
			history = s.opts.CodexStore.RecentHistory
		}
	case "claude":
		if s.opts.ClaudeStore != nil {
			history = s.opts.ClaudeStore.RecentHistory
		}
	}
	if history == nil || !accountpool.ValidName(name) {
		http.NotFound(w, r)
		return
	}
	readings, err := history(name)
	if err != nil {
		writeError(w, 500, errors.New("usage history unavailable"))
		return
	}
	var recent []recentJob
	index, err := jobs.IndexedJobs()
	if err != nil {
		writeError(w, 500, errors.New("job history unavailable"))
		return
	}
	for _, j := range index {
		if j.Agent == agent && j.Account == name && jobs.IsTerminalStatus(j.Status) {
			recent = append(recent, recentJob{j.ID, j.StartedAt, j.Model, j.Status})
		}
	}
	slices.SortFunc(recent, func(a, b recentJob) int { return b.At.Compare(a.At) })
	writeJSON(w, 200, map[string]any{"history": readings, "jobs": recent[:min(5, len(recent))]})
}

func (s *Server) claudeSplit(w http.ResponseWriter, r *http.Request) {
	var split accountpool.ClaudeSplit
	if err := decode(r, &split); err != nil {
		writeError(w, 400, err)
		return
	}
	if err := s.opts.ClaudeStore.SetSplit(split); err != nil {
		writeError(w, 400, err)
		return
	}
	writeJSON(w, 200, split)
}

func (s *Server) claudeRebalance(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Apply bool `json:"apply"`
	}
	if err := decode(r, &req); err != nil {
		writeError(w, 400, err)
		return
	}
	summary, err := s.opts.ClaudeStore.Rebalance(req.Apply)
	if err != nil {
		writeError(w, 400, err)
		return
	}
	writeJSON(w, 200, summary)
}
