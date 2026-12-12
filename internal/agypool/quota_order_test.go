package agypool

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nklisch/peeragent/internal/gemini"
)

func reading(fraction float64, reset, at time.Time) Readings {
	return Readings{Groups: map[string]GroupQuota{gemini.QuotaGroupGemini: fiveHour(fraction, reset)}, At: at}
}

// Ending a watch abandons a read in flight: a cancel reaches agy's group at
// once, however long agy's language server takes to answer.
func TestEndingAWatchNeverWaitsOnARead(t *testing.T) {
	if !QuotaReadable() {
		t.Skip("quota is read on Linux only")
	}
	seam(t, &quotaLimits.jobEvery, 5*time.Millisecond)
	store := poolWith(t)
	started, release := make(chan struct{}, 8), make(chan struct{})
	t.Cleanup(func() { close(release) })
	// One fake for the whole test: reads abandoned in flight still call it.
	var block atomic.Bool
	var reads atomic.Int32
	block.Store(true)
	seam(t, &readAgyQuota, func(context.Context, int) (Readings, error) {
		if block.Load() {
			started <- struct{}{}
			<-release // an unresponsive server that ignores its context
			return Readings{}, context.Canceled
		}
		reads.Add(1)
		return reading(0.5, time.Now().Add(time.Hour), time.Now()), nil
	})
	for _, tc := range []struct {
		name   string
		final  bool
		cancel bool
	}{
		{"cancelled attempt", false, false},
		{"final read while the job is cancelled", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := JobPort{Store: store}.WatchQuota(ctx, "a", 1)
			<-started // a read is in flight
			returned := make(chan struct{})
			go func() { done(tc.final); close(returned) }()
			if tc.cancel {
				<-started // the final read is in flight too
				cancel()
			}
			select {
			case <-returned:
			case <-time.After(time.Second):
				t.Fatal("ending the watch waited on the read")
			}
		})
	}
	// Control: an attempt that ends normally gets its final read.
	block.Store(false)
	JobPort{Store: store}.WatchQuota(context.Background(), "a", 1)(true)
	if reads.Load() < 1 {
		t.Fatalf("final reads %d", reads.Load())
	}
}

// A job choosing an account a probe is reading waits for the probe to end,
// and a probe never claims an account a job runs on.
func TestAProbeAndAJobNeverShareAnAccount(t *testing.T) {
	if !QuotaReadable() {
		t.Skip("quota is read on Linux only")
	}
	store := poolWith(t)
	if err := store.Update(time.Now(), func(cfg *Config, _ *State) ([]Event, error) {
		cfg.Accounts = cfg.Accounts[:1] // only a
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}
	running := map[string][]RunningJob{}
	var runningMu sync.Mutex
	seam(t, &runningJobs, func() (map[string][]RunningJob, error) {
		runningMu.Lock()
		defer runningMu.Unlock()
		return running, nil
	})
	inProbe, release := make(chan struct{}), make(chan struct{})
	seam(t, &probeAgy, func(ctx context.Context, _ string, during func(context.Context, int)) gemini.Outcome {
		close(inProbe)
		<-release
		return gemini.Outcome{Kind: gemini.KindFailed}
	})
	port := JobPort{Store: store}

	// Control: with no probe in flight a job takes a at once.
	if account, refusal, err := port.Next(context.Background(), gemini.Ask{Model: neon}); err != nil || refusal != nil || account.Name != "a" {
		t.Fatalf("no probe: %+v %+v %v", account, refusal, err)
	}
	// Clear the choice's trace and go again with a probe in flight.
	probed := make(chan bool, 1)
	go func() {
		ok, _ := store.ProbeQuota(context.Background(), "a")
		probed <- ok
	}()
	<-inProbe
	chosen := make(chan string, 1)
	go func() {
		account, _, _ := port.Next(context.Background(), gemini.Ask{Model: neon})
		chosen <- account.Name
	}()
	select {
	case name := <-chosen:
		t.Fatalf("job took %q while a probe read it", name)
	case <-time.After(300 * time.Millisecond):
	}
	close(release)
	if ok := <-probed; !ok {
		t.Fatal("the probe did not run")
	}
	select {
	case name := <-chosen:
		if name != "a" {
			t.Fatalf("after the probe the job took %q", name)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the job still waits after the probe ended")
	}

	// A job running on a: no probe claims it, read under the lock.
	runningMu.Lock()
	running["a"] = []RunningJob{{JobID: "j"}}
	runningMu.Unlock()
	if err := store.Update(time.Now(), func(_ *Config, st *State) ([]Event, error) {
		*st = st.Clone()
		account := st.Account("a")
		account.QuotaProbedAt = time.Time{}
		st.Accounts["a"] = account
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}
	if ok, _ := store.ProbeQuota(context.Background(), "a"); ok {
		t.Fatal("probed an account a job runs on")
	}
}

// An older reading never replaces a newer one, whatever order they reach the
// store in.
func TestAnOlderReadingNeverReplacesANewerOne(t *testing.T) {
	reset := t0.Add(3 * time.Hour)
	older, newer := reading(0, reset, t0), reading(0.6, reset, t0.Add(time.Minute))
	for _, tc := range []struct {
		name  string
		order []Readings
	}{
		{"newer lands last", []Readings{older, newer}},
		{"older lands last", []Readings{newer, older}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := State{}
			for _, r := range tc.order {
				st = ApplyQuota(st, "a", r, QuotaFromJob, t0.Add(2*time.Minute))
			}
			q := st.Accounts["a"].Groups[gemini.QuotaGroupGemini].Quota
			if q.Windows[0].Fraction != 0.6 || !q.ReadAt.Equal(t0.Add(time.Minute)) {
				t.Fatalf("kept %+v", q)
			}
			if d := Choose(three(), st, Request{Model: neon, Only: "a"}, t0.Add(3*time.Minute)); d.Refusal != nil {
				t.Fatalf("the older empty reading held a: %+v", d.Refusal)
			}
		})
	}
	// Concurrently through the store, under -race: the newest stands.
	store := poolWith(t)
	base := time.Now().UTC()
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = store.keepReadings("a", reading(float64(i)/10, base.Add(time.Hour), base.Add(time.Duration(i)*time.Second)), QuotaFromJob, base.Add(time.Minute))
		}()
	}
	wg.Wait()
	_, st, _ := store.Load()
	if q := st.Accounts["a"].Groups[gemini.QuotaGroupGemini].Quota; q == nil || q.Windows[0].Fraction != 0.7 {
		t.Fatalf("kept %+v", q)
	}
}

// A probe that changes the choice is followed by a probe of the account the
// choice moves to; a probe that leaves it keeps the move to itself.
func TestAChoiceProbesTheAccountItMovesTo(t *testing.T) {
	if !QuotaReadable() {
		t.Skip("quota is read on Linux only")
	}
	for _, tc := range []struct {
		name   string
		aLeft  float64
		probes []string
	}{
		{"a reads empty: b is probed before the job moves", 0, []string{"a", "b"}},
		{"control: a has room", 0.5, []string{"a"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := poolWith(t)
			if err := store.Update(time.Now(), func(_ *Config, st *State) ([]Event, error) {
				st.Active = map[string]string{gemini.QuotaGroupGemini: "a"}
				return nil, nil
			}); err != nil {
				t.Fatal(err)
			}
			var probesMu sync.Mutex
			var probes []string
			left := map[string]float64{"a": tc.aLeft, "b": 0.8}
			port := JobPort{Store: store, Probe: func(_ context.Context, name string, groups []string) (bool, error) {
				probesMu.Lock()
				probes = append(probes, name)
				probesMu.Unlock()
				now := time.Now().UTC()
				return true, store.keepReadings(name, reading(left[name], now.Add(time.Hour), now), QuotaFromProbe, now)
			}}
			account, _, err := port.Next(context.Background(), gemini.Ask{Model: neon})
			if err != nil || len(probes) != len(tc.probes) || probes[0] != "a" || len(probes) > 1 && probes[1] != tc.probes[1] {
				t.Fatalf("probes %v, took %q, %v", probes, account.Name, err)
			}
		})
	}
}

// Freshness is the asked group's: a fresh Gemini reading does not stand in
// for a missing Opus one.
func TestAProbeIsDueForTheGroupWithoutAReading(t *testing.T) {
	if !QuotaReadable() {
		t.Skip("quota is read on Linux only")
	}
	st := dryAt(0.5, t0.Add(time.Hour), t0)
	now := t0.Add(time.Minute)
	if !probeDue(st, "a", []string{gemini.QuotaGroupNonGoogle}, now) {
		t.Fatal("no probe for Opus, which has no reading")
	}
	if probeDue(st, "a", []string{gemini.QuotaGroupGemini}, now) {
		t.Fatal("control: a probe for Gemini, which has a fresh reading")
	}
}

// Resumes and new jobs both respect the configured usage limit.
func TestAResumeKeepsItsAccountWhileItHasRoom(t *testing.T) {
	if !QuotaReadable() {
		t.Skip("quota is read on Linux only")
	}
	cfg := three()
	stop := 90
	cfg.Accounts[0].Thresholds = &Thresholds{Stop5h: &stop}
	st := dryAt(0.07, t0.Add(time.Hour), t0)
	st.Active = map[string]string{gemini.QuotaGroupGemini: "a"}
	now := t0.Add(time.Minute)
	if d := Choose(cfg, st, Request{Model: neon, Prefer: "a"}, now); d.Account == "a" || d.Refusal != nil {
		t.Fatalf("resume ignored limit: %+v", d)
	}
	if d := Choose(cfg, st, Request{Model: neon}, now); d.Account == "a" {
		t.Fatalf("control: a new job stayed on a low account: %+v", d)
	}
	empty := dryAt(0, t0.Add(time.Hour), t0)
	if d := Choose(cfg, empty, Request{Model: neon, Prefer: "a"}, now); d.Account == "a" {
		t.Fatalf("a resume took an empty account: %+v", d)
	}
}
