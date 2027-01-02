package app

import (
	"context"
	"strings"

	"github.com/nklisch/peeragent/internal/jobs"
)

// FollowerServiceEnvVar disables per-job user service followers when set to
// "off" (same override contract as PEERAGENT_SCOPE).
const FollowerServiceEnvVar = "PEERAGENT_FOLLOWER_SERVICE"

// FollowerManager starts and probes the per-job user service that follows a
// job launched with a declared report (--returns) from launch to report.
type FollowerManager interface {
	Start(executable string, job jobs.Job) (unit string, err error)
	Active(ctx context.Context, unit string) bool
}

const followerPrefix = "peeragent-follow-"

// FollowerUnitName is the transient systemd user service named for jobID.
func FollowerUnitName(jobID string) string {
	return followerPrefix + jobID + ".service"
}

func isValidFollowerUnit(unit string) bool {
	return strings.HasPrefix(unit, followerPrefix) && strings.HasSuffix(unit, ".service") && !strings.ContainsAny(unit, "/ \t\r\n")
}

type noopFollowerManager struct{}

func (noopFollowerManager) Start(string, jobs.Job) (string, error) { return "", nil }
func (noopFollowerManager) Active(context.Context, string) bool    { return false }
