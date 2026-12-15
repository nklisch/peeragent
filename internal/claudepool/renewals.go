package claudepool

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/nklisch/peeragent/internal/jobs"
)

const (
	renewalsFile = "renewals.json"
	renewalsLock = "renewals.lock"

	RenewalEventRenews = "renews"
	RenewalEventEnds   = "ends"

	RenewalCadenceMonthly = "monthly"
	RenewalCadenceAnnual  = "annual"
	RenewalCadenceUnknown = "unknown"

	dueSoonWindowDays = 7
)

// CalendarDate is a date-only local calendar day (YYYY-MM-DD).
type CalendarDate struct {
	Year  int
	Month time.Month
	Day   int
}

// String returns the canonical YYYY-MM-DD form.
func (d CalendarDate) String() string {
	return fmt.Sprintf("%04d-%02d-%02d", d.Year, int(d.Month), d.Day)
}

// ParseCalendarDate parses a strict YYYY-MM-DD calendar date.
func ParseCalendarDate(raw string) (CalendarDate, error) {
	if len(raw) != 10 || raw[4] != '-' || raw[7] != '-' {
		return CalendarDate{}, fmt.Errorf("invalid date %q: expected YYYY-MM-DD", raw)
	}
	for i := 0; i < len(raw); i++ {
		if i == 4 || i == 7 {
			continue
		}
		if raw[i] < '0' || raw[i] > '9' {
			return CalendarDate{}, fmt.Errorf("invalid date %q: expected YYYY-MM-DD", raw)
		}
	}
	parsed, err := time.Parse("2006-01-02", raw)
	if err != nil || parsed.Format("2006-01-02") != raw {
		return CalendarDate{}, fmt.Errorf("invalid date %q: expected YYYY-MM-DD", raw)
	}
	y, m, d := parsed.Date()
	return CalendarDate{Year: y, Month: m, Day: d}, nil
}

// CalendarDateIn returns now's calendar date in loc (time.Local when nil).
func CalendarDateIn(now time.Time, loc *time.Location) CalendarDate {
	if loc == nil {
		loc = time.Local
	}
	y, m, d := now.In(loc).Date()
	return CalendarDate{Year: y, Month: m, Day: d}
}

// LocalCalendarDate returns now's calendar date in the local timezone.
func LocalCalendarDate(now time.Time) CalendarDate {
	return CalendarDateIn(now, time.Local)
}

// CalendarDayDiff returns the signed calendar-day difference (to - from).
// Both dates are placed at UTC midnight so DST transitions never skew day counts.
func CalendarDayDiff(from, to CalendarDate) int {
	t1 := time.Date(from.Year, from.Month, from.Day, 0, 0, 0, 0, time.UTC)
	t2 := time.Date(to.Year, to.Month, to.Day, 0, 0, 0, 0, time.UTC)
	return int(t2.Sub(t1) / (24 * time.Hour))
}

func daysInMonth(year int, month time.Month) int {
	return time.Date(year, month+1, 0, 0, 0, 0, 0, time.UTC).Day()
}

func addMonthsClamped(anchor CalendarDate, months int) CalendarDate {
	total := anchor.Year*12 + int(anchor.Month) - 1 + months
	year := total / 12
	monthIndex := total % 12
	if monthIndex < 0 {
		monthIndex += 12
		year--
	}
	month := time.Month(monthIndex + 1)
	day := min(anchor.Day, daysInMonth(year, month))
	return CalendarDate{Year: year, Month: month, Day: day}
}

func addYearsClamped(anchor CalendarDate, years int) CalendarDate {
	year := anchor.Year + years
	day := min(anchor.Day, daysInMonth(year, anchor.Month))
	return CalendarDate{Year: year, Month: anchor.Month, Day: day}
}

// RenewalEntry is one designer-entered subscription record stored in renewals.json.
type RenewalEntry struct {
	Date    string `json:"date"`
	Event   string `json:"event"`
	Cadence string `json:"cadence"`
	Checked string `json:"checked,omitempty"`
	Source  string `json:"source,omitempty"`
}

// RenewalView is an entry evaluated against a local calendar day for display.
type RenewalView struct {
	Label        string `json:"label,omitempty"`
	Date         string `json:"date"`
	NextDate     string `json:"next_date"`
	Event        string `json:"event"`
	Cadence      string `json:"cadence"`
	Checked      string `json:"checked,omitempty"`
	DaysUntil    int    `json:"days_until"`
	DueSoon      bool   `json:"due_soon,omitempty"`
	Estimated    bool   `json:"estimated,omitempty"`
	CheckBilling bool   `json:"check_billing,omitempty"`
}

// ValidateRenewalEntry checks label and entry fields and returns a normalized copy.
func ValidateRenewalEntry(label string, entry RenewalEntry) (RenewalEntry, error) {
	if !valid(label) {
		return RenewalEntry{}, fmt.Errorf("renewals.json: invalid label %q", label)
	}
	if _, err := ParseCalendarDate(entry.Date); err != nil {
		return RenewalEntry{}, fmt.Errorf("renewals.json: %s: %w", label, err)
	}
	switch entry.Event {
	case RenewalEventRenews, RenewalEventEnds:
	default:
		return RenewalEntry{}, fmt.Errorf("renewals.json: %s: event must be %q or %q", label, RenewalEventRenews, RenewalEventEnds)
	}
	if entry.Cadence == "" {
		entry.Cadence = RenewalCadenceUnknown
	}
	switch entry.Cadence {
	case RenewalCadenceMonthly, RenewalCadenceAnnual, RenewalCadenceUnknown:
	default:
		return RenewalEntry{}, fmt.Errorf("renewals.json: %s: cadence must be %q, %q, or %q", label, RenewalCadenceMonthly, RenewalCadenceAnnual, RenewalCadenceUnknown)
	}
	if entry.Checked != "" {
		if _, err := ParseCalendarDate(entry.Checked); err != nil {
			return RenewalEntry{}, fmt.Errorf("renewals.json: %s: checked: %w", label, err)
		}
	}
	return entry, nil
}

// EvaluateRenewal projects a validated entry against today's local calendar date.
func EvaluateRenewal(label string, entry RenewalEntry, today CalendarDate) (RenewalView, error) {
	norm, err := ValidateRenewalEntry(label, entry)
	if err != nil {
		return RenewalView{}, err
	}
	anchor, _ := ParseCalendarDate(norm.Date)
	diff := CalendarDayDiff(today, anchor)
	view := RenewalView{
		Date:      norm.Date,
		NextDate:  norm.Date,
		Event:     norm.Event,
		Cadence:   norm.Cadence,
		Checked:   norm.Checked,
		DaysUntil: diff,
	}
	if diff >= 0 {
		view.DueSoon = diff <= dueSoonWindowDays
		return view, nil
	}
	if norm.Event == RenewalEventEnds || norm.Cadence == RenewalCadenceUnknown {
		view.CheckBilling = true
		return view, nil
	}
	var projected CalendarDate
	switch norm.Cadence {
	case RenewalCadenceMonthly:
		months := (today.Year-anchor.Year)*12 + int(today.Month-anchor.Month)
		if months < 1 {
			months = 1
		}
		projected = addMonthsClamped(anchor, months)
		if CalendarDayDiff(today, projected) < 0 {
			projected = addMonthsClamped(anchor, months+1)
		}
	case RenewalCadenceAnnual:
		years := today.Year - anchor.Year
		if years < 1 {
			years = 1
		}
		projected = addYearsClamped(anchor, years)
		if CalendarDayDiff(today, projected) < 0 {
			projected = addYearsClamped(anchor, years+1)
		}
	}
	nextDiff := CalendarDayDiff(today, projected)
	view.NextDate = projected.String()
	view.DaysUntil = nextDiff
	view.DueSoon = nextDiff <= dueSoonWindowDays
	view.Estimated = true
	return view, nil
}

// SortRenewalViews orders check-billing entries first, then soonest upcoming date, then label.
func SortRenewalViews(views []RenewalView) {
	slices.SortFunc(views, func(a, b RenewalView) int {
		if a.CheckBilling != b.CheckBilling {
			if a.CheckBilling {
				return -1
			}
			return 1
		}
		if a.DaysUntil != b.DaysUntil {
			if a.DaysUntil < b.DaysUntil {
				return -1
			}
			return 1
		}
		return strings.Compare(a.Label, b.Label)
	})
}

// FormatRenewalSummary renders a concise display line such as "Renews Jan 31 · 47 days".
func FormatRenewalSummary(v RenewalView) string {
	dateText := formatShortDate(v.NextDate, v.DaysUntil)
	if v.CheckBilling {
		verb := "Was"
		if v.Event == RenewalEventEnds {
			verb = "Ended"
		}
		return fmt.Sprintf("Check billing · %s %s · %s", verb, dateText, formatDaysUntil(v.DaysUntil))
	}
	verb := "Renews"
	if v.Event == RenewalEventEnds {
		verb = "Ends"
	}
	return fmt.Sprintf("%s %s · %s", verb, dateText, formatDaysUntil(v.DaysUntil))
}

func formatShortDate(iso string, daysUntil int) string {
	d, err := ParseCalendarDate(iso)
	if err != nil {
		return iso
	}
	t := time.Date(d.Year, d.Month, d.Day, 0, 0, 0, 0, time.UTC)
	if daysUntil >= 330 || daysUntil <= -330 {
		return t.Format("Jan 2, 2006")
	}
	return t.Format("Jan 2")
}

func formatDaysUntil(days int) string {
	switch {
	case days == 0:
		return "today"
	case days == 1:
		return "tomorrow"
	case days > 1:
		return fmt.Sprintf("%d days", days)
	case days == -1:
		return "yesterday"
	default:
		return fmt.Sprintf("%d days ago", -days)
	}
}

// RenewalsPath returns the path to the private renewal calendar file beside the pool store.
func (s Store) RenewalsPath() string {
	return s.Path(renewalsFile)
}

// LoadRenewals reads and validates renewals.json. A missing file returns an empty map and nil error.
// Error messages never include the pool directory path so they are safe to show on the pool page.
func (s Store) LoadRenewals() (map[string]RenewalEntry, error) {
	data, err := os.ReadFile(s.RenewalsPath())
	if errors.Is(err, fs.ErrNotExist) {
		return map[string]RenewalEntry{}, nil
	}
	if err != nil {
		return nil, errors.New("renewals.json: could not read file")
	}
	return ParseRenewalsJSON(data)
}

// ParseRenewalsJSON decodes and validates the contents of renewals.json.
func ParseRenewalsJSON(data []byte) (map[string]RenewalEntry, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return nil, errors.New("renewals.json: file is empty (expected a JSON object)")
	}
	if trimmed[0] != '{' {
		return nil, errors.New("renewals.json: expected a JSON object keyed by account label")
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	var raw map[string]json.RawMessage
	if err := dec.Decode(&raw); err != nil {
		return nil, fmt.Errorf("renewals.json: invalid JSON: %v", err)
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return nil, errors.New("renewals.json: unexpected content after JSON object")
	}
	if raw == nil {
		return nil, errors.New("renewals.json: expected a JSON object keyed by account label")
	}
	labels := make([]string, 0, len(raw))
	for label := range raw {
		labels = append(labels, label)
	}
	slices.Sort(labels)
	out := make(map[string]RenewalEntry, len(raw))
	for _, label := range labels {
		body := bytes.TrimSpace(raw[label])
		if len(body) == 0 || body[0] != '{' {
			return nil, fmt.Errorf("renewals.json: %s: entry must be a JSON object", label)
		}
		var entry RenewalEntry
		if err := json.Unmarshal(body, &entry); err != nil {
			return nil, fmt.Errorf("renewals.json: %s: invalid entry: %v", label, err)
		}
		norm, err := ValidateRenewalEntry(label, entry)
		if err != nil {
			return nil, err
		}
		out[label] = norm
	}
	return out, nil
}

// EvaluateRenewals loads renewals.json and evaluates each entry against now's local calendar day.
func (s Store) EvaluateRenewals(now time.Time) (map[string]RenewalView, error) {
	return s.EvaluateRenewalsAt(LocalCalendarDate(now))
}

// EvaluateRenewalsAt loads renewals.json and evaluates each entry against today.
func (s Store) EvaluateRenewalsAt(today CalendarDate) (map[string]RenewalView, error) {
	entries, err := s.LoadRenewals()
	if err != nil {
		return nil, err
	}
	out := make(map[string]RenewalView, len(entries))
	for label, entry := range entries {
		view, err := EvaluateRenewal(label, entry, today)
		if err != nil {
			return nil, err
		}
		out[label] = view
	}
	return out, nil
}

// SetRenewal adds or updates one label in renewals.json without touching pool store files.
func (s Store) SetRenewal(label string, entry RenewalEntry) (RenewalEntry, error) {
	norm, err := ValidateRenewalEntry(label, entry)
	if err != nil {
		return RenewalEntry{}, err
	}
	if err := os.MkdirAll(s.Root, 0o700); err != nil {
		return RenewalEntry{}, err
	}
	err = jobs.WithFileLock(s.Path(renewalsLock), func() error {
		entries, err := s.LoadRenewals()
		if err != nil {
			return err
		}
		entries[label] = norm
		return writeRenewalsFile(s.RenewalsPath(), entries)
	})
	return norm, err
}

// RemoveRenewal deletes one label from renewals.json without touching pool store files.
func (s Store) RemoveRenewal(label string) error {
	if !valid(label) {
		return fmt.Errorf("invalid label %q", label)
	}
	if _, err := os.Stat(s.RenewalsPath()); errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("no renewal entry for %s", label)
	}
	if err := os.MkdirAll(s.Root, 0o700); err != nil {
		return err
	}
	return jobs.WithFileLock(s.Path(renewalsLock), func() error {
		entries, err := s.LoadRenewals()
		if err != nil {
			return err
		}
		if _, ok := entries[label]; !ok {
			return fmt.Errorf("no renewal entry for %s", label)
		}
		delete(entries, label)
		return writeRenewalsFile(s.RenewalsPath(), entries)
	})
}

func writeRenewalsFile(path string, entries map[string]RenewalEntry) error {
	if entries == nil {
		entries = map[string]RenewalEntry{}
	}
	data, err := json.MarshalIndent(entries, "", "  ")
	if err != nil {
		return err
	}
	return jobs.AtomicWriteFile(path, append(data, '\n'), 0o600)
}
