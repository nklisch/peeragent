package accountpool

import "testing"

func TestLegacyLimits(t *testing.T) {
	stop, reserve := 95, 20
	a := Account{Name: "blue", Thresholds: &Thresholds{Stop5h: &stop, Reserve5h: &reserve, StopWeekly: &stop, ReserveWeekly: &reserve}}
	if got := ResolveThresholds(nil, a); got.Stop5h != 80 || got.StopWeekly != 80 {
		t.Fatal(got)
	}
	reserve = 1
	if got := ResolveThresholds(nil, a); got.Stop5h != 95 || got.StopWeekly != 95 {
		t.Fatal(got)
	}
	if got := ResolveThresholds(nil, Account{}); got.Stop5h != 90 || got.StopWeekly != 98 {
		t.Fatal(got)
	}
}
