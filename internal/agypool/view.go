package agypool

import (
	"time"

	"github.com/nklisch/peeragent/internal/accountpool"
)

// View builds the status at now.
func View(cfg Config, st State, running map[string][]RunningJob, now time.Time) Status {
	return accountpool.View(Spec, cfg, st, running, now)
}
