package poolpage

import (
	"math"
	"net/http"
	"time"

	"github.com/nklisch/peeragent/internal/agypool"
	"github.com/nklisch/peeragent/internal/gemini"
)

// T3 Code's HTTP quota source (HttpQuotaResponse, version 1): one account per
// pool account and a window per quota group: a spent or cooling group at 100%
// until it is back; otherwise the share agy reported used while that reading
// counts (fresh, its window not yet reset), with its reset while the window
// is in use. A group with no reading that counts has no window: a bar would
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
			switch group.State {
			case "spent":
				entry.Windows = append(entry.Windows, T3Window{ID: group.Group, Kind: "other", Label: name + " spent", UsedPercent: 100, ResetsAt: iso(group.HeldUntil)})
			case "cooling":
				entry.Windows = append(entry.Windows, T3Window{ID: group.Group + "-cooling", Kind: "other", Label: name + " cooling", UsedPercent: 100, ResetsAt: iso(account.CooldownUntil)})
			default:
				if q := group.Quota; q != nil && !q.Stale {
					window := T3Window{ID: group.Group, Kind: "other", Label: name, UsedPercent: math.Round((1-q.Fraction)*1000) / 10}
					if q.Fraction < 1 {
						window.ResetsAt = iso(q.ResetAt)
					}
					entry.Windows = append(entry.Windows, window)
				}
			}
		}
		feed.Accounts = append(feed.Accounts, entry)
	}
	return feed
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
	writeJSON(w, http.StatusOK, T3Feed(cfg, status))
}
