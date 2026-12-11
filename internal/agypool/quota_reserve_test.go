package agypool

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/nklisch/peeragent/internal/gemini"
)

// onlyA makes a pool of account a alone.
func onlyA(t *testing.T) Store {
	t.Helper()
	store := poolWith(t)
	if err := store.Update(time.Now(), func(cfg *Config, _ *State) ([]Event, error) {
		cfg.Accounts = cfg.Accounts[:1]
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}
	return store
}

// A probe's agy is stopped inside its reservation however long the claim's
// index read took, so a job never takes the account while it is alive.
func TestAProbeEndsInsideItsReservation(t *testing.T) {
	if !QuotaReadable() {
		t.Skip("quota is read on Linux only")
	}
	seam(t, &quotaLimits.probing, 1500*time.Millisecond)
	seam(t, &quotaLimits.stop, 300*time.Millisecond)
	for _, tc := range []struct {
		name string
		// hangs: the probe's agy runs until its context ends.
		hangs bool
	}{
		{"an agy that runs until stopped, after a slow index read", true},
		{"control: a probe that ends at once", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := onlyA(t)
			seam(t, &runningJobs, func() (map[string][]RunningJob, error) {
				time.Sleep(600 * time.Millisecond) // a slow index under the lock
				return map[string][]RunningJob{}, nil
			})
			var mu sync.Mutex
			var stopped time.Time
			started := make(chan struct{})
			seam(t, &probeAgy, func(ctx context.Context, _ string, _ func(context.Context, int)) gemini.Outcome {
				close(started)
				if tc.hangs {
					<-ctx.Done()
				}
				mu.Lock()
				stopped = time.Now()
				mu.Unlock()
				return gemini.Outcome{Kind: gemini.KindFailed}
			})
			go func() { _, _ = store.ProbeQuota(context.Background(), "a") }()
			<-started
			begin := time.Now()
			account, _, err := JobPort{Store: store}.Next(context.Background(), gemini.Ask{Model: neon})
			chosen := time.Now()
			if err != nil || account.Name != "a" {
				t.Fatalf("took %q, %v", account.Name, err)
			}
			mu.Lock()
			defer mu.Unlock()
			if stopped.IsZero() || chosen.Before(stopped) {
				t.Fatalf("the job took a at %v while the probe's agy ran until %v", chosen, stopped)
			}
			if !tc.hangs && chosen.Sub(begin) > time.Second {
				t.Fatalf("the job waited %v on a probe that had ended", chosen.Sub(begin))
			}
		})
	}
}

// An index read slower than its bound claims nothing.
func TestASlowIndexReadClaimsNoProbe(t *testing.T) {
	if !QuotaReadable() {
		t.Skip("quota is read on Linux only")
	}
	seam(t, &quotaLimits.scan, 100*time.Millisecond)
	seam(t, &probeAgy, func(context.Context, string, func(context.Context, int)) gemini.Outcome {
		return gemini.Outcome{Kind: gemini.KindFailed}
	})
	for _, tc := range []struct {
		name  string
		delay time.Duration
		want  bool
	}{{"slow index", 300 * time.Millisecond, false}, {"control: quick index", 0, true}} {
		t.Run(tc.name, func(t *testing.T) {
			store := onlyA(t)
			seam(t, &runningJobs, func() (map[string][]RunningJob, error) {
				time.Sleep(tc.delay)
				return map[string][]RunningJob{}, nil
			})
			if probed, _ := store.ProbeQuota(context.Background(), "a"); probed != tc.want {
				t.Fatalf("probed %v, want %v", probed, tc.want)
			}
			_, st, _ := store.Load()
			if !st.Accounts["a"].QuotaProbing.IsZero() {
				t.Fatal("a reservation outlived its probe")
			}
		})
	}
}

// A reading taken before a window reset never holds after it, once the
// reading that window held is gone.
func TestAReadingFromBeforeAResetNeverHoldsAfterIt(t *testing.T) {
	if !QuotaReadable() {
		t.Skip("quota is read on Linux only")
	}
	firstReset := t0.Add(time.Hour)
	st := ApplyQuota(State{}, "a", reading(0.6, firstReset, t0.Add(10*time.Minute)), QuotaFromJob, t0.Add(10*time.Minute))
	afterReset := firstReset.Add(time.Minute)
	st = Tidy(three(), st, afterReset)
	if st.Accounts["a"].Groups[gemini.QuotaGroupGemini].Quota != nil {
		t.Fatal("the reading outlived its window")
	}
	for _, tc := range []struct {
		name string
		read time.Time
		held bool
	}{
		{"a zero read before the newest arrives late", t0.Add(5 * time.Minute), false},
		{"control: a zero read after the reset", afterReset, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			late := ApplyQuota(st, "a", reading(0, firstReset.Add(5*time.Hour), tc.read), QuotaFromJob, afterReset)
			d := Choose(three(), late, Request{Model: neon, Only: "a"}, afterReset.Add(time.Second))
			if (d.Refusal != nil) != tc.held {
				t.Fatalf("held %v, want %v: %+v", d.Refusal != nil, tc.held, d)
			}
		})
	}
}

// After waiting on another process's probe, the choice probes again what it
// now turns on: the probe found the active account empty, so the account the
// group moves to is read before the job takes it.
func TestAfterWaitingOnAProbeTheChoiceProbesAgain(t *testing.T) {
	if !QuotaReadable() {
		t.Skip("quota is read on Linux only")
	}
	for _, tc := range []struct {
		name   string
		aLeft  float64
		probes []string
		took   string
	}{
		{"the other probe finds a empty", 0, []string{"b"}, "b"},
		{"control: the other probe finds room", 0.5, nil, "a"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := poolWith(t)
			if err := store.Update(time.Now(), func(_ *Config, st *State) ([]Event, error) {
				st.Active = map[string]string{gemini.QuotaGroupGemini: "a"}
				*st = st.Clone()
				account := st.Account("a")
				account.QuotaProbing = time.Now().Add(time.Minute) // another process probes a
				st.Accounts["a"] = account
				return nil, nil
			}); err != nil {
				t.Fatal(err)
			}
			go func() {
				time.Sleep(300 * time.Millisecond)
				now := time.Now().UTC()
				_ = store.Update(now, func(_ *Config, st *State) ([]Event, error) {
					*st = ApplyQuota(*st, "a", reading(tc.aLeft, now.Add(time.Hour), now), QuotaFromProbe, now)
					account := st.Account("a")
					account.QuotaProbing = time.Time{}
					st.Accounts["a"] = account
					return nil, nil
				})
			}()
			var mu sync.Mutex
			var probes []string
			port := JobPort{Store: store, Probe: func(_ context.Context, name string, _ []string) (bool, error) {
				mu.Lock()
				probes = append(probes, name)
				mu.Unlock()
				now := time.Now().UTC()
				return true, store.keepReadings(name, reading(0.8, now.Add(time.Hour), now), QuotaFromProbe, now)
			}}
			account, _, err := port.Next(context.Background(), gemini.Ask{Model: neon})
			mu.Lock()
			defer mu.Unlock()
			if err != nil || account.Name != tc.took || len(probes) != len(tc.probes) || len(probes) > 0 && probes[0] != tc.probes[0] {
				t.Fatalf("took %q, probes %v, %v", account.Name, probes, err)
			}
		})
	}
}
