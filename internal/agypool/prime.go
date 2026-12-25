package agypool

import (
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

func shortPrimeError(text string) string { return accountpool.ShortPrimeError(text) }
