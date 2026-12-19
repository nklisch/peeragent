package agypool

import (
	"errors"
	"regexp"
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
	// ask bounds one usage read: a job's first opens its side session
	// (about two seconds on agy 1.6), then /usage answers in under one.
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
	ask:        20 * time.Second,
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

var (
	errNoQuota    = errors.New("agy's usage report names no quota group yet")
	errUnreadable = errors.New("agy's usage report is not in the form expected")
)

// usageGroup is a group's line in /usage's Quota section ("- **Gemini
// Models**"), usageLimit a limit's line beneath it ("- Weekly Limit
// Remaining: 64% (resets 2026-12-26 03:02 UTC)").
var (
	usageGroup   = regexp.MustCompile(`^-\s+\*\*(.+?)\*\*\s*:?\s*(.*)$`)
	usageLimit   = regexp.MustCompile(`^-\s+(.+?):\s*(.+)$`)
	usagePercent = regexp.MustCompile(`^(\d+(?:\.\d+)?)\s*%`)
	usageCount   = regexp.MustCompile(`^(\d+)\s+remaining`)
	usageReset   = regexp.MustCompile(`\(resets\s+([^)]+)\)`)
)

// ParseUsage reads each quota group's limits from the Markdown text agy's
// /usage command answers: a "### Quota" section with a bold line per group
// and a line per limit beneath it, each a whole percent left or a count left,
// with its reset to the minute in agy's zone (loc's, unless the text names
// UTC). A limit that is "disabled" or whose information is unavailable is
// left out. Text that has no Quota section, or a limit line that reads as
// none of these, is errUnreadable.
func ParseUsage(text string, loc *time.Location) (Readings, error) {
	out := Readings{Groups: map[string]GroupQuota{}}
	inQuota, sawQuota := false, false
	group, groupLabel := "", ""
	for _, raw := range strings.Split(text, "\n") {
		line := strings.TrimSpace(raw)
		if strings.HasPrefix(line, "#") {
			inQuota = strings.EqualFold(strings.TrimSpace(strings.TrimLeft(line, "#")), "Quota")
			sawQuota = sawQuota || inQuota
			group, groupLabel = "", ""
			continue
		}
		if !inQuota || line == "" {
			continue
		}
		if m := usageGroup.FindStringSubmatch(line); m != nil {
			groupLabel = strings.TrimSpace(m[1])
			group = summaryGroup(groupLabel)
			if group == "" && !slices.Contains(out.Unknown, groupLabel) {
				out.Unknown = append(out.Unknown, groupLabel)
			}
			continue
		}
		m := usageLimit.FindStringSubmatch(line)
		if m == nil {
			if strings.Contains(strings.ToLower(line), "unavailable") {
				continue
			}
			return out, errUnreadable
		}
		if groupLabel == "" {
			return out, errUnreadable
		}
		window, ok := usageWindow(m[1])
		if !ok || group == "" {
			continue
		}
		w, ok, err := usageValue(m[2], loc)
		if err != nil {
			return out, err
		}
		if !ok {
			continue
		}
		w.ID, w.Window = group+"-"+window, window
		q := out.Groups[group]
		q.Windows = append(q.Windows, w)
		out.Groups[group] = q
	}
	if !sawQuota {
		return out, errUnreadable
	}
	if len(out.Groups) == 0 {
		return out, errNoQuota
	}
	return out, nil
}

// usageWindow is the pool's name for a limit's label.
func usageWindow(label string) (string, bool) {
	lower := strings.ToLower(label)
	switch {
	case strings.Contains(lower, "weekly"):
		return "weekly", true
	case strings.Contains(lower, "five hour"), strings.Contains(lower, "5 hour"), strings.Contains(lower, "5-hour"):
		return "5h", true
	case strings.Contains(lower, "daily"):
		return "daily", true
	}
	return "", false
}

// usageValue reads one limit's value. ok is false for a limit with no
// reading: disabled, or its information unavailable.
func usageValue(value string, loc *time.Location) (Window, bool, error) {
	value = strings.TrimSpace(value)
	lower := strings.ToLower(value)
	if lower == "disabled" || strings.Contains(lower, "unavailable") {
		return Window{}, false, nil
	}
	var w Window
	switch {
	case usagePercent.MatchString(value):
		pct, err := strconv.ParseFloat(usagePercent.FindStringSubmatch(value)[1], 64)
		if err != nil {
			return Window{}, false, errUnreadable
		}
		w.Fraction = min(max(pct/100, 0), 1)
	case usageCount.MatchString(value):
		n, err := strconv.ParseInt(usageCount.FindStringSubmatch(value)[1], 10, 64)
		if err != nil {
			return Window{}, false, errUnreadable
		}
		w.Amount = &n
		if n > 0 {
			w.Fraction = 1
		}
	default:
		return Window{}, false, errUnreadable
	}
	if m := usageReset.FindStringSubmatch(value); m != nil {
		reset, err := parseUsageTime(m[1], loc)
		if err != nil {
			return Window{}, false, err
		}
		w.ResetAt = reset
	}
	return w, true, nil
}

// parseUsageTime reads a reset as /usage prints it: "2026-12-26 03:02 UTC",
// or in agy's local zone by its abbreviation ("MST") or offset ("+0530").
// agy runs in the pool's own environment, so an abbreviation is loc's; one
// loc does not know is errUnreadable rather than a guess.
func parseUsageTime(text string, loc *time.Location) (time.Time, error) {
	text = strings.TrimSpace(text)
	for _, layout := range []string{"2006-01-02 15:04 -0700", "2006-01-02 15:04 -07:00", "2006-01-02 15:04 -07"} {
		if t, err := time.Parse(layout, text); err == nil {
			return t.UTC(), nil
		}
	}
	t, err := time.ParseInLocation("2006-01-02 15:04 MST", text, loc)
	if err != nil {
		return time.Time{}, errUnreadable
	}
	name, offset := t.Zone()
	if offset == 0 && name != "UTC" && name != "GMT" && t.Location() != loc {
		return time.Time{}, errUnreadable
	}
	return t.UTC(), nil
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
