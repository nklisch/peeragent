package poolpage

import (
	"errors"
	"net/http"
	"slices"
	"time"

	"github.com/nklisch/peeragent/internal/accountpool"
	"github.com/nklisch/peeragent/internal/jobs"
)

func (s *Server) claudeAccount(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Window string `json:"window"`
		Limit  *int   `json:"limit"`
	}
	if err := decode(r, &req); err != nil {
		writeError(w, 400, err)
		return
	}
	name, action := r.PathValue("name"), r.PathValue("action")
	store := s.opts.ClaudeStore
	var err error
	switch action {
	case "add", "login":
		err = store.Login(r.Context(), name, action == "add")
	case "enable", "disable":
		_, err = store.SetEnabled(name, action == "enable")
	case "route":
		err = store.TakeOver(name, req.Window)
	case "limit":
		if req.Limit == nil {
			err = errors.New("choose a limit")
		} else {
			err = store.Limit(name, req.Window, *req.Limit)
		}
	default:
		http.NotFound(w, r)
		return
	}
	if err != nil {
		writeError(w, 400, err)
		return
	}
	writeJSON(w, 200, struct{}{})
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
	var history func() ([]accountpool.QuotaHistoryEntry, error)
	agent := provider
	switch provider {
	case "agy":
		history = s.opts.Store.QuotaHistory
		agent = "gemini"
	case "codex":
		if s.opts.CodexStore != nil {
			history = s.opts.CodexStore.QuotaHistory
		}
	case "claude":
		if s.opts.ClaudeStore != nil {
			history = s.opts.ClaudeStore.QuotaHistory
		}
	}
	if history == nil || !accountpool.ValidName(name) {
		http.NotFound(w, r)
		return
	}
	entries, err := history()
	if err != nil {
		writeError(w, 500, errors.New("usage history unavailable"))
		return
	}
	var readings []accountpool.QuotaHistoryEntry
	counts := map[string]int{}
	for i := len(entries) - 1; i >= 0; i-- {
		e := entries[i]
		if e.Account == name && counts[e.Group] < 24 {
			readings = append(readings, e)
			counts[e.Group]++
		}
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
