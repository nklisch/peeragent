package executil

import (
	"context"
	"strings"
	"sync/atomic"
)

type jobContext struct {
	ID, Dir  string
	Attempts *atomic.Int32
}
type jobContextKey struct{}

func WithJobContext(ctx context.Context, id, dir string) context.Context {
	return context.WithValue(ctx, jobContextKey{}, jobContext{ID: id, Dir: dir, Attempts: &atomic.Int32{}})
}

func jobAttemptCounter(ctx context.Context) *atomic.Int32 {
	job, _ := ctx.Value(jobContextKey{}).(jobContext)
	return job.Attempts
}

// JobDir returns the directory assigned by the launcher for this job.
func JobDir(ctx context.Context) string {
	job, _ := ctx.Value(jobContextKey{}).(jobContext)
	return job.Dir
}

func jobEnvironment(ctx context.Context, env []string) []string {
	job, ok := ctx.Value(jobContextKey{}).(jobContext)
	if !ok {
		return env
	}
	// Replace inherited parent-job identity for nested delegations.
	filtered := make([]string, 0, len(env)+2)
	for _, item := range env {
		key, _, _ := strings.Cut(item, "=")
		if strings.EqualFold(key, "PEERAGENT_JOB_ID") || strings.EqualFold(key, "PEERAGENT_JOB_DIR") {
			continue
		}
		filtered = append(filtered, item)
	}
	return append(filtered, "PEERAGENT_JOB_ID="+job.ID, "PEERAGENT_JOB_DIR="+job.Dir)
}
