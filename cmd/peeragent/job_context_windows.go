package main

import (
	"context"
	"fmt"
	"os"

	"github.com/nklisch/peeragent/internal/jobs"
)

// asyncJobContext ends when `peeragent --cancel` asks this worker to stop, as
// SIGTERM ends it on Unix. A worker that cannot be asked still runs its job;
// its log says so, and a cancel then reports that it could not stop it.
func asyncJobContext() (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(context.Background())
	asked, err := jobs.AcceptStop()
	if err != nil {
		fmt.Fprintln(os.Stderr, "peeragent: --cancel cannot stop this job's worker: "+err.Error())
		return ctx, cancel
	}
	go func() {
		select {
		case <-asked:
			cancel()
		case <-ctx.Done():
		}
	}()
	return ctx, cancel
}
