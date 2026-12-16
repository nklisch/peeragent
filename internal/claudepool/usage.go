// Package claudepool manages independent Claude Code sign-ins and usage.
// Claude Code owns login and refresh in each private config directory.
package claudepool

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/nklisch/peeragent/internal/accountpool"
)

var (
	unavailable = errors.New("Claude Code did not report subscription usage")
	rateLimited = errors.New("Claude asked to wait before reading usage again")
)

type usageRateLimitError struct {
	delay time.Duration
}

func (e *usageRateLimitError) Error() string { return rateLimited.Error() }
func (e *usageRateLimitError) Unwrap() error { return rateLimited }

// Start outside any project. In particular, never inherit a gateway, API
// key, session or alternate account from the process serving the page.
func command(ctx context.Context, dir string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "claude", args...)
	cmd.Dir = dir
	// The broad nonessential-traffic switch also suppresses get_usage,
	// leaving a fresh account without any routable window.
	cmd.Env = []string{"CLAUDE_CONFIG_DIR=" + dir, "DISABLE_TELEMETRY=1", "DISABLE_ERROR_REPORTING=1", "DISABLE_AUTOUPDATER=1"}
	for _, k := range []string{"PATH", "HOME", "USER", "LANG", "TMPDIR", "SYSTEMROOT", "USERPROFILE", "LOCALAPPDATA", "APPDATA", "DISPLAY", "WAYLAND_DISPLAY", "XDG_RUNTIME_DIR", "DBUS_SESSION_BUS_ADDRESS", "XAUTHORITY"} {
		if v, ok := os.LookupEnv(k); ok {
			cmd.Env = append(cmd.Env, k+"="+v)
		}
	}
	cmd.WaitDelay = 2 * time.Second
	return cmd
}

type usageWindow struct {
	Name  string    `json:"display_name"`
	Used  *float64  `json:"utilization"`
	Reset time.Time `json:"resets_at"`
}

// The provider's weekly_scoped rows identify the model by display name.
type scopedWindow struct {
	Kind    string    `json:"kind"`
	Percent *float64  `json:"percent"`
	Reset   time.Time `json:"resets_at"`
	Scope   struct {
		Model struct {
			Name string `json:"display_name"`
		} `json:"model"`
	} `json:"scope"`
}

type usageReply struct {
	Type     string `json:"type"`
	Response struct {
		ID      string `json:"request_id"`
		Subtype string `json:"subtype"`
		Error   string `json:"error"`
		Data    struct {
			Available bool `json:"rate_limits_available"`
			Limits    struct {
				Short  usageWindow    `json:"five_hour"`
				Week   usageWindow    `json:"seven_day"`
				Apps   usageWindow    `json:"seven_day_oauth_apps"`
				Opus   usageWindow    `json:"seven_day_opus"`
				Sonnet usageWindow    `json:"seven_day_sonnet"`
				Fable  usageWindow    `json:"seven_day_fable"`
				Haiku  usageWindow    `json:"seven_day_haiku"`
				Scoped []scopedWindow `json:"limits"`
				Models []usageWindow  `json:"model_scoped"`
			} `json:"rate_limits"`
		} `json:"response"`
	} `json:"response"`
}

func parseUsage(r io.Reader) ([]accountpool.Window, error) {
	dec := json.NewDecoder(io.LimitReader(r, 1<<20))
	for {
		var msg usageReply
		if dec.Decode(&msg) != nil {
			return nil, unavailable
		}
		if msg.Type != "control_response" || msg.Response.ID != "meter" {
			continue
		}
		if msg.Response.Subtype != "success" {
			lower := strings.ToLower(msg.Response.Error)
			if strings.Contains(lower, "429") || strings.Contains(lower, "rate limit") || strings.Contains(lower, "too many requests") || strings.Contains(lower, "try again") {
				return nil, &usageRateLimitError{delay: accountpool.ParseWaitDelay(msg.Response.Error)}
			}
			return nil, unavailable
		}
		if !msg.Response.Data.Available {
			return nil, unavailable
		}
		l := msg.Response.Data.Limits
		var windows []accountpool.Window
		seen := map[string]bool{}
		add := func(key string, w usageWindow) {
			if seen[key] || w.Used == nil || *w.Used < 0 || *w.Used > 100 {
				return
			}
			seen[key] = true
			windows = append(windows, accountpool.Window{ID: key, Window: key, Fraction: (100 - *w.Used) / 100, ResetAt: w.Reset})
		}
		add("5h", l.Short)
		add("weekly", l.Week)
		add("apps", l.Apps)
		for _, m := range l.Models {
			key := strings.ToLower(strings.TrimSpace(m.Name))
			if model(key) {
				add(key, m)
			}
		}
		for _, row := range l.Scoped {
			key := strings.ToLower(strings.TrimSpace(row.Scope.Model.Name))
			if row.Kind == "weekly_scoped" && model(key) {
				add(key, usageWindow{Used: row.Percent, Reset: row.Reset})
			}
		}
		add("fable", l.Fable)
		add("haiku", l.Haiku)
		add("opus", l.Opus)
		add("sonnet", l.Sonnet)
		if len(windows) == 0 {
			return nil, unavailable
		}
		return windows, nil
	}
}

func readUsage(ctx context.Context, dir string) ([]accountpool.Window, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := command(ctx, dir, "-p", "--verbose", "--input-format", "stream-json", "--output-format", "stream-json", "--no-session-persistence", "--setting-sources", "user", "--strict-mcp-config")
	cmd.Stdin = strings.NewReader(`{"type":"control_request","request_id":"meter","request":{"subtype":"get_usage","skip_behaviors":true}}` + "\n")
	out, err := cmd.StdoutPipe()
	if err != nil || cmd.Start() != nil {
		return nil, errors.New("could not start Claude Code")
	}
	windows, err := parseUsage(out)
	out.Close()
	cmd.Wait()
	return windows, err
}
