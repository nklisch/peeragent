package accountpool

import (
	"bytes"
	"os"
	"testing"
	"time"
)

func TestOnlyVisibleStopsLimitUsage(t *testing.T) {
	spec := &Spec{Groups: []string{"codex"}, QuotaReadable: func() bool { return true }, GroupForModel: func(string) string { return "codex" }}
	s := Store{Root: t.TempDir(), Spec: spec}
	const legacy = `{"accounts":[{"name":"blue","enabled":true,"automatic":true,"thresholds":{"stop_weekly":100,"reserve_weekly":5,"reserve_5h":15}},{"name":"default"}]}`
	if err := os.WriteFile(s.Path("pool.json"), []byte(legacy), 0600); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if err := s.Update(now, func(_ *Config, st *State) ([]Event, error) {
		*st = ApplyQuota(spec, *st, "blue", Readings{Groups: map[string]GroupQuota{"codex": {Windows: []Window{
			{Window: "weekly", Fraction: .03}, {Window: "5h", Fraction: .01},
		}}}}, QuotaFromProbe, now)
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(s.Path("pool.json"))
	if err != nil || bytes.Contains(raw, []byte("reserve_")) {
		t.Fatal("reserve was not migrated", err)
	}
	check := func(short, weekly int, ready bool) {
		t.Helper()
		cfg, st, err := s.Load()
		if err != nil {
			t.Fatal(err)
		}
		v := View(spec, cfg, st, nil, now)
		if limits := v.Accounts[0].Thresholds; limits.Stop5h != short || limits.StopWeekly != weekly {
			t.Fatal(limits)
		}
		if defaults := v.Accounts[1].Thresholds; defaults.Stop5h != 90 || defaults.StopWeekly != 98 {
			t.Fatal(defaults)
		}
		d := Choose(spec, cfg, st, Request{}, now)
		if (d.Account == "blue") != ready || (v.Groups[0].Ready == 1) != ready {
			t.Fatalf("routing and page disagree with limits %d and %d", short, weekly)
		}
	}
	check(85, 95, false)
	for _, stop := range []int{97, 0, 100} {
		full := 100
		if _, err := s.SetThresholds("blue", Thresholds{Stop5h: &full, StopWeekly: &stop}); err != nil {
			t.Fatal(err)
		}
		check(100, stop, stop == 100)
	}
}
