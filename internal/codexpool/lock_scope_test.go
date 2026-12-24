package codexpool

import (
	"context"
	"testing"
	"time"

	"github.com/nklisch/peeragent/internal/accountpool"
	"github.com/nklisch/peeragent/internal/jobs"
)

// The job index and the job's own record can take seconds on a busy machine,
// so neither is touched while other launches wait for the pool.
func TestSlowStepsLeaveThePoolFree(t *testing.T) {
	store := Store{Root: t.TempDir()}
	if err := store.Update(time.Now(), func(cfg *Config, _ *State) ([]Event, error) {
		cfg.Accounts = []Account{{Name: "a", Enabled: true, Automatic: true}}
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}
	free := map[string]int{}
	check := func(step string) {
		if err := jobs.TryWithFileLock(store.base().Path("pool.lock"), func() error { return nil }); err != nil {
			t.Errorf("%s under the pool's lock: %v", step, err)
		}
		free[step]++
	}
	real := runningJobs
	t.Cleanup(func() { runningJobs = real })
	runningJobs = (func() (map[string][]RunningJob, error) {
		check("index read")
		return map[string][]RunningJob{"a": {{JobID: "j"}}}, nil
	})
	_, _ = store.ProbeQuotaFor(context.Background(), "a", Groups)
	port := JobPort{Store: store, OnChoose: func(string) error { check("job record"); return nil }}.base()
	if account, refusal, err := port.Next(context.Background(), accountpool.Ask{}); err != nil || refusal != nil || account.Name != "a" {
		t.Fatalf("next: %+v %+v %v", account, refusal, err)
	}
	if free["index read"] == 0 || free["job record"] != 1 {
		t.Fatalf("steps seen: %v", free)
	}
}
