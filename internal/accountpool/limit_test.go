package accountpool

import (
	"encoding/json"
	"testing"
	"time"
)

func TestOnlyVisibleStopsLimitUsage(t *testing.T) {
	var a Account
	if err := json.Unmarshal([]byte(`{"name":"blue","enabled":true,"automatic":true,"thresholds":{"stop_weekly":100,"reserve_weekly":5,"reserve_5h":10}}`), &a); err != nil {
		t.Fatal(err)
	}
	spec := &Spec{Groups: []string{"weekly"}, QuotaReadable: func() bool { return true }, GroupForModel: func(string) string { return "weekly" }}
	now := time.Now()
	cfg := Config{Accounts: []Account{a}}
	st := ApplyQuota(spec, State{}, a.Name, Readings{Groups: map[string]GroupQuota{"weekly": {Windows: []Window{{Window: "weekly", Fraction: .03}, {Window: "5h", Fraction: .01}}}}}, QuotaFromProbe, now)
	if got := ResolveThresholds(spec, a); got.Stop5h != 100 || got.StopWeekly != 100 {
		t.Fatal(got)
	}
	if d := Choose(spec, cfg, st, Request{}, now); d.Account != "blue" {
		t.Fatal("legacy reserve capped a window")
	}
	for _, stop := range []int{97, 0, 100} {
		a.Thresholds.StopWeekly = &stop
		d := Choose(spec, cfg, st, Request{}, now)
		if (d.Account == "blue") != (stop == 100) {
			t.Fatalf("wrong placement at %d%%", stop)
		}
	}
}
