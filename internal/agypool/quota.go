package agypool

import (
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nklisch/peeragent/internal/accountpool"
	"github.com/nklisch/peeragent/internal/gemini"
)

// Where a quota reading came from.
const (
	QuotaFromJob   = accountpool.QuotaFromJob
	QuotaFromProbe = accountpool.QuotaFromProbe
)

// NotStarted is what a full limit says in place of its reset.
const NotStarted = accountpool.NotStarted

var quotaLimits = struct {
	jobEvery   time.Duration
	probeEvery time.Duration
	fresh      time.Duration
	low        float64
	lowWeekly  float64
	ask, up    time.Duration
	probe      time.Duration
	choose     time.Duration
	probing    time.Duration
	stop       time.Duration
	scan       time.Duration
	newestKept time.Duration
}{
	jobEvery:   time.Minute,
	probeEvery: 10 * time.Minute,
	fresh:      10 * time.Minute,
	low:        0.10,
	lowWeekly:  0.02,
	ask:        3 * time.Second,
	up:         8 * time.Second,
	probe:      45 * time.Second,
	choose:     45 * time.Second,
	probing:    60 * time.Second,
	stop:       10 * time.Second,
	scan:       5 * time.Second,
	newestKept: 24 * time.Hour,
}

func currentQuotaLimits() accountpool.QuotaLimits {
	return accountpool.QuotaLimits{
		JobEvery:   quotaLimits.jobEvery,
		ProbeEvery: quotaLimits.probeEvery,
		Fresh:      quotaLimits.fresh,
		Low:        quotaLimits.low,
		LowWeekly:  quotaLimits.lowWeekly,
		Ask:        quotaLimits.ask,
		Up:         quotaLimits.up,
		Probe:      quotaLimits.probe,
		Choose:     quotaLimits.choose,
		Probing:    quotaLimits.probing,
		Stop:       quotaLimits.stop,
		Scan:       quotaLimits.scan,
		NewestKept: quotaLimits.newestKept,
	}
}

var errNoQuota = errors.New("agy's quota summary names no group yet")

type quotaSummary struct {
	Response *struct {
		Groups []struct {
			DisplayName string `json:"displayName"`
			Buckets     []struct {
				BucketID          string          `json:"bucketId"`
				Window            string          `json:"window"`
				RemainingFraction *float64        `json:"remainingFraction"`
				RemainingAmount   json.RawMessage `json:"remainingAmount"`
				Disabled          bool            `json:"disabled"`
				ResetTime         string          `json:"resetTime"`
			} `json:"buckets"`
		} `json:"groups"`
		BankedResets []struct {
			Claimable      bool `json:"claimable"`
			RemainingCount int  `json:"remainingCount"`
		} `json:"bankedResets"`
	} `json:"response"`
}

// ParseQuotaSummary reads each quota group's limits from
// RetrieveUserQuotaSummary's answer.
func ParseQuotaSummary(body []byte) (Readings, error) {
	var summary quotaSummary
	if err := json.Unmarshal(body, &summary); err != nil {
		return Readings{}, errors.New("agy's quota summary is not the JSON expected")
	}
	if summary.Response == nil {
		return Readings{}, errors.New("agy's answer carries no quota summary")
	}
	out := Readings{Groups: map[string]GroupQuota{}}
	for _, banked := range summary.Response.BankedResets {
		if banked.Claimable {
			out.Banked += max(banked.RemainingCount, 1)
		}
	}
	for _, g := range summary.Response.Groups {
		group := summaryGroup(g.DisplayName)
		if group == "" {
			if !slices.Contains(out.Unknown, g.DisplayName) {
				out.Unknown = append(out.Unknown, g.DisplayName)
			}
			continue
		}
		var windows []Window
		for _, b := range g.Buckets {
			if b.Disabled {
				continue
			}
			w := Window{ID: b.BucketID, Window: b.Window}
			if b.ResetTime != "" {
				reset, err := time.Parse(time.RFC3339, b.ResetTime)
				if err != nil {
					continue
				}
				w.ResetAt = reset.UTC()
			}
			switch amount, ok := parseAmount(b.RemainingAmount); {
			case b.RemainingFraction != nil:
				w.Fraction = min(max(*b.RemainingFraction, 0), 1)
			case ok:
				w.Amount = &amount
				if amount > 0 {
					w.Fraction = 1
				}
			}
			windows = append(windows, w)
		}
		if len(windows) > 0 {
			out.Groups[group] = GroupQuota{Windows: windows}
		}
	}
	if len(out.Groups) == 0 {
		return out, errNoQuota
	}
	return out, nil
}

func parseAmount(raw json.RawMessage) (int64, bool) {
	if len(raw) == 0 || string(raw) == "null" {
		return 0, false
	}
	var text string
	if json.Unmarshal(raw, &text) != nil {
		text = string(raw)
	}
	n, err := strconv.ParseInt(strings.TrimSpace(text), 10, 64)
	return n, err == nil
}

func summaryGroup(name string) string {
	lower := strings.ToLower(name)
	switch {
	case strings.Contains(lower, "gemini"):
		return gemini.QuotaGroupGemini
	case strings.Contains(lower, "claude"), strings.Contains(lower, "gpt"):
		return gemini.QuotaGroupNonGoogle
	}
	return ""
}

// ApplyQuota keeps a reading of account name, stamped with when it was read.
func ApplyQuota(st State, name string, readings Readings, source string, now time.Time) State {
	return accountpool.ApplyQuota(Spec, st, name, readings, source, now)
}

// WindowName is a window's length for people: Weekly, 5-hour, Daily.
func WindowName(window string) string { return accountpool.WindowName(window) }

func claimJobRead(st State, name string, now time.Time) (State, bool) {
	return accountpool.ClaimJobRead(Spec, st, name, now)
}

func probeDue(st State, name string, groups []string, now time.Time) bool {
	return accountpool.ProbeDue(Spec, st, name, groups, now)
}

func claimProbe(st State, name string, groups []string, now time.Time) (State, accountpool.Reservation, bool) {
	return accountpool.ClaimProbe(Spec, st, name, groups, now)
}

func unknownModelEvents(prior []Event, labels []string, account string, now time.Time) []Event {
	return accountpool.UnknownModelEvents(Spec, prior, labels, account, now)
}
