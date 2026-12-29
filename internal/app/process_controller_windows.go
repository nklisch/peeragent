package app

import (
	"time"

	"github.com/nklisch/peeragent/internal/jobs"
)

// TerminateAndWait asks the worker to stop through the event it made at start,
// then ends the Job Object that holds it and everything it started.
func (processController) TerminateAndWait(identity jobs.ProcessIdentity, termGrace, killGrace time.Duration) error {
	return jobs.StopWorker(identity, termGrace, killGrace)
}
