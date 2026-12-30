package main

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/nklisch/peeragent/internal/accountpool"
	"github.com/nklisch/peeragent/internal/agypool"
	"github.com/nklisch/peeragent/internal/gemini"
)

func TestPoolStatusTextWordingMatchesPage(t *testing.T) {
	loc := time.Local
	now := time.Date(2026, 12, 30, 13, 5, 0, 0, loc).UTC()
	jan2 := time.Date(2027, 1, 2, 3, 2, 0, 0, loc).UTC()
	jan5 := time.Date(2027, 1, 5, 18, 38, 0, 0, loc).UTC()
	dec27 := time.Date(2026, 12, 27, 12, 0, 0, 0, loc).UTC()
	dec28 := time.Date(2026, 12, 28, 14, 0, 0, 0, loc).UTC()
	dec30End := time.Date(2026, 12, 30, 16, 6, 0, 0, loc).UTC()

	cfg := agypool.Config{Accounts: []agypool.Account{
		{Name: "cobalt", Priority: 0, Enabled: true, Automatic: true},
		{Name: "amber", Priority: 1, Enabled: true, Automatic: true},
		{Name: "dusk", Priority: 2, Enabled: true, Automatic: true},
	}}
	st := agypool.State{}
	st = agypool.ApplyQuota(st, "cobalt", agypool.Readings{
		At: now,
		Groups: map[string]agypool.GroupQuota{
			gemini.QuotaGroupGemini: {Windows: []agypool.Window{
				{ID: "gemini-weekly", Window: "weekly", Fraction: 0.55, ResetAt: jan5},
				{ID: "gemini-5h", Window: "5h", Fraction: 1.0, ResetAt: now.Add(5 * time.Hour)},
			}},
		},
	}, agypool.QuotaFromProbe, now)
	st = agypool.ApplyQuota(st, "amber", agypool.Readings{
		At: now,
		Groups: map[string]agypool.GroupQuota{
			gemini.QuotaGroupGemini: {Windows: []agypool.Window{
				{ID: "gemini-weekly", Window: "weekly", Fraction: 1.0, ResetAt: jan2},
				{ID: "gemini-5h", Window: "5h", Fraction: 0.99, ResetAt: now.Add(4 * time.Hour)},
			}},
		},
	}, agypool.QuotaFromProbe, now)
	st, _ = accountpool.Observe(agypool.Spec, st, "dusk", "gemini-4-neon", accountpool.Outcome{
		Kind:       accountpool.KindQuota,
		Message:    "Individual quota reached",
		ResetsAt:   dec30End,
		ResetFrom:  accountpool.ResetFromStop,
		QuotaGroup: gemini.QuotaGroupGemini,
	}, "job-1", dec27)
	st = agypool.ApplyQuota(st, "dusk", agypool.Readings{
		At: dec28,
		Groups: map[string]agypool.GroupQuota{
			gemini.QuotaGroupGemini: {Windows: []agypool.Window{
				{ID: "gemini-weekly", Window: "weekly", Fraction: 1.0, ResetAt: dec30End},
				{ID: "gemini-5h", Window: "5h", Fraction: 0.99, ResetAt: now.Add(4 * time.Hour)},
			}},
		},
	}, agypool.QuotaFromProbe, dec28)

	var out bytes.Buffer
	err := renderPoolStatus(&out, agypool.Spec, "/tmp/test-pool", func(time.Time) (accountpool.Status, error) {
		return agypool.View(cfg, st, nil, now), nil
	}, false)
	if err != nil {
		t.Fatal(err)
	}
	text := out.String()
	for _, want := range []string{
		"1. amber · next job goes here",
		"2. cobalt · then this one",
		"3. dusk · refused on Dec 27, readings say free since Dec 28, trying again",
		"5-hour 100% left, not started: begins at first use",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("missing %q in:\n%s", want, text)
		}
	}
	// 5-hour must appear before Weekly for every account.
	idx5h := strings.Index(text, "5-hour 99% left")
	idxWeekly := strings.Index(text, "Weekly 100% left, resets")
	if idx5h < 0 || idxWeekly < 0 || idx5h > idxWeekly {
		t.Fatalf("expected 5-hour before fixed-reset Weekly in:\n%s", text)
	}
}
