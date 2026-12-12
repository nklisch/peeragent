package accountpool

import (
	"encoding/json"
	"os"
	"reflect"
	"testing"
	"time"
)

func TestImportAndHourlyHistory(t *testing.T) {
	s := Store{Root: t.TempDir()}
	now := time.Date(2026, 1, 11, 10, 0, 0, 0, time.UTC)
	old := now.Add(-fullHistory - time.Hour)
	var want []QuotaHistoryEntry
	var data []byte
	for _, at := range []time.Time{old, old.Add(time.Minute), now.Add(-fullHistory), now.Add(-fullHistory + time.Minute)} {
		for _, k := range []accountGroupKey{{"a", "one"}, {"a", "two"}, {"b", "one"}} {
			e := QuotaHistoryEntry{At: at, Account: k.account, Group: k.group, Source: "probe", Windows: []Window{{Window: "weekly", Fraction: .53}, {Window: "5h", Fraction: .7}}}
			want = append(want, e)
			b, _ := json.Marshal(e)
			data = append(append(data, b...), '\n')
		}
	}
	path := s.Path("quota-history.jsonl")
	if err := os.WriteFile(path, append(data, '{'), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.QuotaHistory(); err == nil {
		t.Fatal("partial import succeeded")
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	// Legacy events have one compact JSON object per line.
	b, _ := json.Marshal(Event{At: old, Text: "first"})
	if err := os.WriteFile(s.Path("events.jsonl"), b, 0600); err != nil {
		t.Fatal(err)
	}
	q := quotaFile{Accounts: map[string]quotaAccount{"a": {ProbedAt: now, Groups: map[string]quotaGroup{"one": {Quota: &Quota{ReadAt: now, Windows: want[0].Windows}}}}}}
	if err := writeJSON(s.Path("quota.json"), q); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		got, err := s.QuotaHistory()
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("import got %d of %d: %v", len(got), len(want), err)
		}
	}
	_, st, err := s.Load()
	if err != nil || !reflect.DeepEqual(quotaOf(st), q) {
		t.Fatalf("current: %+v %v", quotaOf(st), err)
	}
	if events, err := s.Events(); err != nil || len(events) != 1 || events[0].Text != "first" {
		t.Fatalf("events: %v %v", events, err)
	}
	db, err := s.openDB(false)
	if err != nil {
		t.Fatal(err)
	}
	last := want[0]
	last.At = now
	err = save(db, now, nil, []QuotaHistoryEntry{last}, nil)
	db.Close()
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.QuotaHistory()
	if err != nil || !reflect.DeepEqual(got, append(want[3:], last)) {
		t.Fatalf("thinning: %+v %v", got, err)
	}
}
