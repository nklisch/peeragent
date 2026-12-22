package agypool

import (
	"context"
	"time"

	"github.com/nklisch/peeragent/internal/accountpool"
	"github.com/nklisch/peeragent/internal/gemini"
)

// PrimePrompt is the tiny prompt a priming job sends to start an account's
// weekly quota window at its stagger slot.
const PrimePrompt = accountpool.PrimePrompt

var primeLimits = struct {
	retryDelays   []time.Duration
	timeout       time.Duration
	cancelTimeout time.Duration
	inFlight      time.Duration
	failureGuard  time.Duration
}{
	retryDelays:   []time.Duration{time.Minute, 10 * time.Minute, time.Hour},
	timeout:       3 * time.Minute,
	cancelTimeout: 15 * time.Second,
	inFlight:      4 * time.Minute,
	failureGuard:  10 * time.Minute,
}

func currentPrimeLimits() accountpool.PrimeLimits {
	return accountpool.PrimeLimits{
		RetryDelays:   primeLimits.retryDelays,
		Timeout:       primeLimits.timeout,
		CancelTimeout: primeLimits.cancelTimeout,
		InFlight:      primeLimits.inFlight,
		FailureGuard:  primeLimits.failureGuard,
	}
}

// PrimeModel is the model alias peeragent uses to prime a quota group.
func PrimeModel(group string) string {
	if group == gemini.QuotaGroupNonGoogle {
		return "opus-5.5"
	}
	return "neon"
}

// PrimeDue reports whether account name should be primed for group at now.
func PrimeDue(cfg Config, st State, name, group string, now time.Time) bool {
	return accountpool.PrimeDue(Spec, cfg, st, name, group, now)
}

// NextPrimeCandidate returns the first account in group's slot plan that is
// due to be primed at now.
func NextPrimeCandidate(cfg Config, st State, group string, now time.Time) (string, bool) {
	return accountpool.NextPrimeCandidate(Spec, cfg, st, group, now)
}

// PrimeNext checks group for an account due to be primed and primes it once.
func (s Store) PrimeNext(
	ctx context.Context,
	group string,
	nowFn func() time.Time,
	probeFn func(ctx context.Context, account string, groups []string) (bool, error),
	runFn func(ctx context.Context, account, group string) error,
) (account string, ran bool, err error) {
	return s.base().PrimeNext(ctx, group, nowFn, probeFn, runFn)
}

// RunPrimeJob runs one priming job as an ordinary pinned peeragent CLI job.
func (s Store) RunPrimeJob(ctx context.Context, exe, account, group string) error {
	return s.base().RunPrimeJob(ctx, exe, account, group)
}

func shortPrimeError(text string) string { return accountpool.ShortPrimeError(text) }
