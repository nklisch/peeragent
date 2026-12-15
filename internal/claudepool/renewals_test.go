package claudepool

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nklisch/peeragent/internal/accountpool"
)

func date(y int, m time.Month, d int) CalendarDate {
	return CalendarDate{Year: y, Month: m, Day: d}
}

func TestRenewalCountdownAndDueSoon(t *testing.T) {
	today := date(2026, time.December, 15)

	cases := []struct {
		name        string
		entry       RenewalEntry
		wantNext    string
		wantDays    int
		wantDueSoon bool
		wantEst     bool
		wantCheck   bool
		wantSummary string
	}{
		{
			name:        "future 47 days",
			entry:       RenewalEntry{Date: "2027-01-31", Event: RenewalEventRenews, Cadence: RenewalCadenceMonthly, Checked: "2026-12-15"},
			wantNext:    "2027-01-31",
			wantDays:    47,
			wantDueSoon: false,
			wantSummary: "Renews Jan 31 · 47 days",
		},
		{
			name:        "today",
			entry:       RenewalEntry{Date: "2026-12-15", Event: RenewalEventRenews, Cadence: RenewalCadenceMonthly},
			wantNext:    "2026-12-15",
			wantDays:    0,
			wantDueSoon: true,
			wantSummary: "Renews Dec 15 · today",
		},
		{
			name:        "tomorrow",
			entry:       RenewalEntry{Date: "2026-12-16", Event: RenewalEventEnds, Cadence: RenewalCadenceUnknown},
			wantNext:    "2026-12-16",
			wantDays:    1,
			wantDueSoon: true,
			wantSummary: "Ends Dec 16 · tomorrow",
		},
		{
			name:        "within seven days",
			entry:       RenewalEntry{Date: "2026-12-22", Event: RenewalEventRenews, Cadence: RenewalCadenceAnnual},
			wantNext:    "2026-12-22",
			wantDays:    7,
			wantDueSoon: true,
			wantSummary: "Renews Dec 22 · 7 days",
		},
		{
			name:        "eight days not due soon",
			entry:       RenewalEntry{Date: "2026-12-23", Event: RenewalEventRenews, Cadence: RenewalCadenceAnnual},
			wantNext:    "2026-12-23",
			wantDays:    8,
			wantDueSoon: false,
			wantSummary: "Renews Dec 23 · 8 days",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := EvaluateRenewal("slot-a", tc.entry, today)
			if err != nil {
				t.Fatalf("EvaluateRenewal: %v", err)
			}
			if got.NextDate != tc.wantNext || got.DaysUntil != tc.wantDays || got.DueSoon != tc.wantDueSoon || got.Estimated != tc.wantEst || got.CheckBilling != tc.wantCheck {
				t.Fatalf("got %+v", got)
			}
			if summary := FormatRenewalSummary(got); summary != tc.wantSummary {
				t.Fatalf("summary = %q, want %q", summary, tc.wantSummary)
			}
		})
	}
}

func TestRenewalCalendarDaysIgnoreElapsedHoursAndDST(t *testing.T) {
	loc, err := time.LoadLocation("America/Denver")
	if err != nil {
		t.Skipf("timezone unavailable: %v", err)
	}
	// 22:30 local on Dec 15 is already Dec 16 in UTC, and only 1.5h before local midnight,
	// yet Dec 16 is still 1 calendar day away in the local zone.
	lateEvening := time.Date(2026, time.December, 15, 22, 30, 0, 0, loc)
	today := CalendarDateIn(lateEvening, loc)
	if today.String() != "2026-12-15" {
		t.Fatalf("today = %s, want 2026-12-15", today)
	}
	view, err := EvaluateRenewal("slot-a", RenewalEntry{Date: "2026-12-16", Event: RenewalEventRenews, Cadence: RenewalCadenceMonthly}, today)
	if err != nil {
		t.Fatal(err)
	}
	if view.DaysUntil != 1 {
		t.Fatalf("DaysUntil = %d, want 1", view.DaysUntil)
	}

	// Across spring-forward DST (2027-03-14 in America/Denver is a 23-hour day):
	// 2027-03-13 to 2027-03-15 is 2 calendar days, not 47/24 = 1.
	beforeDST := CalendarDateIn(time.Date(2027, time.March, 13, 12, 0, 0, 0, loc), loc)
	if diff := CalendarDayDiff(beforeDST, date(2027, time.March, 15)); diff != 2 {
		t.Fatalf("DST spring-forward diff = %d, want 2", diff)
	}
	// Across fall-back DST (2027-11-07 is a 25-hour day): 2027-11-06 to 2027-11-08 is 2 calendar days.
	beforeFall := CalendarDateIn(time.Date(2027, time.November, 6, 12, 0, 0, 0, loc), loc)
	if diff := CalendarDayDiff(beforeFall, date(2027, time.November, 8)); diff != 2 {
		t.Fatalf("DST fall-back diff = %d, want 2", diff)
	}
}

func TestRenewalMonthEndClampingPreservesAnchorDay(t *testing.T) {
	entry := RenewalEntry{
		Date:    "2027-01-31",
		Event:   RenewalEventRenews,
		Cadence: RenewalCadenceMonthly,
		Checked: "2026-12-15",
	}
	cases := []struct {
		today    CalendarDate
		wantNext string
		wantDays int
		wantEst  bool
	}{
		{date(2027, time.January, 31), "2027-01-31", 0, false},
		{date(2027, time.February, 1), "2027-02-28", 27, true},
		{date(2027, time.February, 28), "2027-02-28", 0, true},
		{date(2027, time.March, 1), "2027-03-31", 30, true},
		{date(2027, time.March, 31), "2027-03-31", 0, true},
		{date(2027, time.April, 1), "2027-04-30", 29, true},
		{date(2027, time.May, 1), "2027-05-31", 30, true},
		// Next leap February clamps to 29, then returns to 31 in March.
		{date(2028, time.February, 1), "2028-02-29", 28, true},
		{date(2028, time.March, 1), "2028-03-31", 30, true},
	}
	for _, tc := range cases {
		got, err := EvaluateRenewal("slot-a", entry, tc.today)
		if err != nil {
			t.Fatalf("today=%s: %v", tc.today, err)
		}
		if got.NextDate != tc.wantNext || got.DaysUntil != tc.wantDays || got.Estimated != tc.wantEst || got.CheckBilling {
			t.Fatalf("today=%s: got %+v, want next=%s days=%d est=%v", tc.today, got, tc.wantNext, tc.wantDays, tc.wantEst)
		}
	}
}

func TestRenewalLeapDayAnnualProjection(t *testing.T) {
	entry := RenewalEntry{
		Date:    "2024-02-29",
		Event:   RenewalEventRenews,
		Cadence: RenewalCadenceAnnual,
		Checked: "2024-02-01",
	}
	cases := []struct {
		today    CalendarDate
		wantNext string
		wantDays int
		wantEst  bool
	}{
		{date(2024, time.February, 29), "2024-02-29", 0, false},
		{date(2024, time.March, 1), "2025-02-28", 364, true},
		{date(2025, time.February, 28), "2025-02-28", 0, true},
		{date(2025, time.March, 1), "2026-02-28", 364, true},
		{date(2027, time.March, 1), "2028-02-29", 365, true},
		{date(2028, time.February, 28), "2028-02-29", 1, true},
		{date(2028, time.February, 29), "2028-02-29", 0, true},
		{date(2028, time.March, 1), "2029-02-28", 364, true},
	}
	for _, tc := range cases {
		got, err := EvaluateRenewal("slot-leap", entry, tc.today)
		if err != nil {
			t.Fatalf("today=%s: %v", tc.today, err)
		}
		if got.NextDate != tc.wantNext || got.DaysUntil != tc.wantDays || got.Estimated != tc.wantEst || got.CheckBilling {
			t.Fatalf("today=%s: got %+v, want next=%s days=%d est=%v", tc.today, got, tc.wantNext, tc.wantDays, tc.wantEst)
		}
	}
}

func TestRenewalEndsAndUnknownNeverRollForward(t *testing.T) {
	today := date(2026, time.December, 15)
	cases := []struct {
		name        string
		entry       RenewalEntry
		wantSummary string
	}{
		{
			name:        "passed ends monthly",
			entry:       RenewalEntry{Date: "2026-12-10", Event: RenewalEventEnds, Cadence: RenewalCadenceMonthly},
			wantSummary: "Check billing · Ended Dec 10 · 5 days ago",
		},
		{
			name:        "passed ends annual",
			entry:       RenewalEntry{Date: "2026-12-14", Event: RenewalEventEnds, Cadence: RenewalCadenceAnnual},
			wantSummary: "Check billing · Ended Dec 14 · yesterday",
		},
		{
			name:        "passed renews unknown cadence",
			entry:       RenewalEntry{Date: "2026-12-10", Event: RenewalEventRenews, Cadence: RenewalCadenceUnknown},
			wantSummary: "Check billing · Was Dec 10 · 5 days ago",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := EvaluateRenewal("slot-b", tc.entry, today)
			if err != nil {
				t.Fatal(err)
			}
			if !got.CheckBilling || got.Estimated || got.DueSoon || got.NextDate != tc.entry.Date || got.DaysUntil >= 0 {
				t.Fatalf("got %+v", got)
			}
			if summary := FormatRenewalSummary(got); summary != tc.wantSummary {
				t.Fatalf("summary = %q, want %q", summary, tc.wantSummary)
			}
		})
	}
}

func TestRenewalsMissingInvalidAndPoolIsolation(t *testing.T) {
	root := t.TempDir()
	t.Setenv("PEERAGENT_CLAUDE_POOL_DIR", root)
	store, err := Open()
	if err != nil {
		t.Fatal(err)
	}

	// Missing renewals.json returns empty map without error.
	got, err := store.EvaluateRenewalsAt(date(2026, time.December, 15))
	if err != nil || len(got) != 0 {
		t.Fatalf("missing file: got %v, err %v", got, err)
	}

	// Set, read, verify pool updates never touch renewals.json.
	saved, err := store.SetRenewal("slot-a", RenewalEntry{
		Date:    "2027-01-31",
		Event:   RenewalEventRenews,
		Cadence: RenewalCadenceMonthly,
		Checked: "2026-12-15",
	})
	if err != nil || saved.Cadence != RenewalCadenceMonthly {
		t.Fatalf("SetRenewal: %+v, %v", saved, err)
	}
	rawBefore, err := os.ReadFile(store.RenewalsPath())
	if err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC()
	if err := store.Update(now, func(cfg *accountpool.Config, _ *accountpool.State) ([]accountpool.Event, error) {
		cfg.Accounts = []accountpool.Account{{Name: "slot-a", Enabled: true, Automatic: true}}
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SetEnabled("slot-a", false); err != nil {
		t.Fatal(err)
	}
	if err := store.Limit("slot-a", "weekly", 95); err != nil {
		t.Fatal(err)
	}
	rawAfter, err := os.ReadFile(store.RenewalsPath())
	if err != nil {
		t.Fatal(err)
	}
	if string(rawBefore) != string(rawAfter) {
		t.Fatalf("pool rewrite modified renewals.json:\nbefore: %s\nafter: %s", rawBefore, rawAfter)
	}

	// Invalid files produce safe errors (without pool root) and leave Snapshot working.
	badInputs := []struct {
		name string
		body string
		want string
	}{
		{"malformed json", `{not json`, "invalid JSON"},
		{"array", `[]`, "expected a JSON object"},
		{"null root", `null`, "expected a JSON object"},
		{"null entry", `{"slot-a": null}`, "must be a JSON object"},
		{"bad date", `{"slot-a": {"date": "2027-02-30", "event": "renews", "cadence": "monthly"}}`, "expected YYYY-MM-DD"},
		{"bad event", `{"slot-a": {"date": "2027-01-31", "event": "paused", "cadence": "monthly"}}`, "event must be"},
		{"bad cadence", `{"slot-a": {"date": "2027-01-31", "event": "renews", "cadence": "weekly"}}`, "cadence must be"},
		{"bad checked", `{"slot-a": {"date": "2027-01-31", "event": "renews", "cadence": "monthly", "checked": "2026/12/15"}}`, "checked"},
		{"email label", `{"a@example.org": {"date": "2027-01-31", "event": "renews", "cadence": "monthly"}}`, "invalid label"},
	}
	for _, tc := range badInputs {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(filepath.Join(root, "renewals.json"), []byte(tc.body), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := store.EvaluateRenewalsAt(date(2026, time.December, 15))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got err %v, want substring %q", err, tc.want)
			}
			if strings.Contains(err.Error(), root) {
				t.Fatalf("error leaked pool root: %v", err)
			}
			// Pool snapshot stays completely healthy.
			if view, snapErr := store.Snapshot(now); snapErr != nil || len(view.Accounts) != 1 {
				t.Fatalf("Snapshot failed with invalid renewals.json: %v, %+v", snapErr, view)
			}
			// SetRenewal refuses to clobber a broken hand-edited file.
			if _, setErr := store.SetRenewal("slot-b", RenewalEntry{Date: "2027-03-01", Event: RenewalEventRenews}); setErr == nil {
				t.Fatal("SetRenewal overwrote invalid renewals.json")
			}
		})
	}
}

func TestRenewalSortOrder(t *testing.T) {
	views := []RenewalView{
		{Label: "slot-c", DaysUntil: 47},
		{Label: "slot-a", DaysUntil: 3, DueSoon: true},
		{Label: "slot-d", DaysUntil: -2, CheckBilling: true},
		{Label: "slot-b", DaysUntil: -5, CheckBilling: true},
		{Label: "slot-e", DaysUntil: 3, DueSoon: true},
	}
	SortRenewalViews(views)
	var labels []string
	for _, v := range views {
		labels = append(labels, v.Label)
	}
	if got := strings.Join(labels, ","); got != "slot-b,slot-d,slot-a,slot-e,slot-c" {
		t.Fatalf("sorted order = %s", got)
	}
}
