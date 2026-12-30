package poolpage

import (
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/nklisch/peeragent/internal/agypool"
	"github.com/nklisch/peeragent/internal/codexpool"
	"github.com/nklisch/peeragent/internal/gemini"
)

// T3 Code's HTTP quota source (HttpQuotaResponse, version 1): one account per
// pool account, and per quota group each of its limits (weekly, 5-hour) at
// the share agy reported used while that reading counts (fresh, the limit not
// yet refilled), with its reset while it is in use; a group held by a stop
// its reading does not explain, or cooling, adds a window at 100% until it is
// back. A group with no reading that counts sends no limits: a bar would
// claim a usage nobody read lately. A poll of the feed probes idle accounts
// as the page's does.

// T3Quota is the feed's body.
type T3Quota struct {
	Version  int         `json:"version"`
	Accounts []T3Account `json:"accounts"`
}

// T3Account is one pool account.
type T3Account struct {
	ID                 string     `json:"id"`
	Label              string     `json:"label"`
	ProviderInstanceID string     `json:"providerInstanceId,omitempty"`
	Windows            []T3Window `json:"windows"`
}

// T3Window is one held or cooling quota group. Kind is always "other".
type T3Window struct {
	ID          string  `json:"id"`
	Kind        string  `json:"kind"`
	Label       string  `json:"label"`
	UsedPercent float64 `json:"usedPercent"`
	ResetsAt    string  `json:"resetsAt,omitempty"`
}

// T3Feed builds the feed from the pool's status and accounts.
func T3Feed(cfg agypool.Config, status agypool.Status) T3Quota {
	instances := map[string]string{}
	for _, account := range cfg.Accounts {
		instances[account.Name] = account.T3Instance
	}
	feed := T3Quota{Version: 1, Accounts: []T3Account{}}
	for _, account := range status.Accounts {
		entry := T3Account{ID: account.Name, Label: "Antigravity · " + account.Name, ProviderInstanceID: instances[account.Name], Windows: []T3Window{}}
		for _, group := range account.Groups {
			name := groupName(group.Group)
			empty := false
			if q := group.Quota; q != nil && !q.Stale {
				for _, w := range q.Windows {
					window := T3Window{ID: group.Group + "-" + w.Window, Kind: t3Kind(w.Window), Label: name + " " + strings.ToLower(agypool.WindowName(w.Window)),
						UsedPercent: math.Round((1-w.Fraction)*1000) / 10}
					if w.HasFixedReset(q.ReadAt) {
						window.ResetsAt = iso(w.ResetAt)
					}
					empty = empty || w.Fraction <= 0
					entry.Windows = append(entry.Windows, window)
				}
			}
			switch {
			case (group.State == "spent" || group.State == "at_limit" || group.State == "held") && !empty:
				entry.Windows = append(entry.Windows, T3Window{ID: group.Group, Kind: "other", Label: name + " spent", UsedPercent: 100, ResetsAt: iso(group.HeldUntil)})
			case group.State == "cooling":
				entry.Windows = append(entry.Windows, T3Window{ID: group.Group + "-cooling", Kind: "other", Label: name + " cooling", UsedPercent: 100, ResetsAt: iso(account.CooldownUntil)})
			}
		}
		feed.Accounts = append(feed.Accounts, entry)
	}
	return feed
}

// t3Kind is T3's kind for one of agy's windows: the 5-hour limit is a
// session window.
func t3Kind(window string) string {
	switch window {
	case "weekly":
		return "weekly"
	case "5h":
		return "session"
	}
	return "other"
}

// groupName is a quota group's short name for a window's label.
func groupName(group string) string {
	if group == gemini.QuotaGroupNonGoogle {
		return "Opus"
	}
	return "Gemini"
}

func iso(at time.Time) string {
	if at.IsZero() {
		return ""
	}
	return at.UTC().Format(time.RFC3339)
}

func (s *Server) t3(w http.ResponseWriter, _ *http.Request) {
	cfg, _, err := s.opts.Store.Load()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	status, err := s.opts.Store.Snapshot(s.now())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	s.probes.idle(status)
	feed := T3Feed(cfg, status)
	if s.opts.CodexStore != nil {
		if codexCfg, _, err := s.opts.CodexStore.Load(); err == nil {
			if codexStatus, err := s.opts.CodexStore.Snapshot(s.now()); err == nil {
				s.codexProbes.idle(codexStatus)
				feed.Accounts = append(feed.Accounts, t3CodexAccounts(codexCfg, codexStatus)...)
			}
		}
	}
	writeJSON(w, http.StatusOK, feed)
}

func t3CodexAccounts(cfg codexpool.Config, status codexpool.Status) []T3Account {
	instances := map[string]string{}
	for _, account := range cfg.Accounts {
		instances[account.Name] = account.T3Instance
	}
	var out []T3Account
	for _, account := range status.Accounts {
		entry := T3Account{ID: "codex-" + account.Name, Label: "Codex · " + account.Name, ProviderInstanceID: instances[account.Name], Windows: []T3Window{}}
		for _, group := range account.Groups {
			empty := false
			if q := group.Quota; q != nil && !q.Stale {
				for _, w := range q.Windows {
					window := T3Window{
						ID:          "codex-" + w.Window,
						Kind:        t3Kind(w.Window),
						Label:       "Codex " + strings.ToLower(codexpool.WindowName(w.Window)),
						UsedPercent: math.Round((1-w.Fraction)*1000) / 10,
					}
					if w.HasFixedReset(q.ReadAt) {
						window.ResetsAt = iso(w.ResetAt)
					}
					empty = empty || w.Fraction <= 0
					entry.Windows = append(entry.Windows, window)
				}
			}
			if (group.State == "spent" || group.State == "at_limit" || group.State == "held") && !empty {
				entry.Windows = append(entry.Windows, T3Window{ID: "codex-spent", Kind: "other", Label: "Codex spent", UsedPercent: 100, ResetsAt: iso(group.HeldUntil)})
			}
		}
		out = append(out, entry)
	}
	return out
}
