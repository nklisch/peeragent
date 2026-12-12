// Package accountpool implements the shared multi-account pool logic used by
// both the Antigravity (agypool) and Codex (codexpool) account pools:
// account configuration, quota tracking, weekly staggering and priming,
// selection, hold/cooldown observation, persistence under one lock, desktop
// notifications, and job-attempt hand-on.
package accountpool

import (
	"time"
)

// Kind says how an attempt ended, in the terms an account pool acts on.
type Kind string

const (
	KindSuccess            Kind = "success"
	KindQuota              Kind = "quota"
	KindSignIn             Kind = "sign_in"
	KindVerification       Kind = "verification"
	KindBusy               Kind = "busy"
	KindBrokenConversation Kind = "broken_conversation"
	KindOutputLimit        Kind = "output_limit"
	KindInterrupted        Kind = "interrupted"
	KindFailed             Kind = "failed"
)

// Usage scopes of a stop the pool decided.
const (
	ScopePool    = "pool"
	ScopeAccount = "account"
)

// Where a quota stop's reset came from.
const (
	ResetFromStop        = "stop"
	ResetFromDiagnostics = "diagnostics"
	ResetFromDefault     = "default"
)

// Outcome is the verdict on one attempt.
type Outcome struct {
	Kind            Kind
	Message         string
	ResetsAt        time.Time
	ResetFrom       string
	QuotaGroup      string
	RetryDelay      time.Duration
	VerificationURL string
}

// ResetObserved says a quota stop's reset is one the target named, as against
// the default hold.
func (o Outcome) ResetObserved() bool {
	return o.Kind == KindQuota && (o.ResetFrom == ResetFromStop || o.ResetFrom == ResetFromDiagnostics)
}

// Refusal says why no account can take the attempt; it ends the job.
type Refusal struct {
	Kind     Kind
	Message  string
	ResetsAt time.Time
	Scope    string
}

// QuotaLimits bound how often quota is read and how long a reading counts.
type QuotaLimits struct {
	JobEvery   time.Duration
	ProbeEvery time.Duration
	Fresh      time.Duration
	Low        float64
	LowWeekly  float64
	Ask        time.Duration
	Up         time.Duration
	Probe      time.Duration
	Choose     time.Duration
	Probing    time.Duration
	Stop       time.Duration
	Scan       time.Duration
	NewestKept time.Duration
}

// DefaultQuotaLimits returns the standard starting values for quota reading.
func DefaultQuotaLimits() QuotaLimits {
	return QuotaLimits{
		JobEvery:   time.Minute,
		ProbeEvery: 10 * time.Minute,
		Fresh:      10 * time.Minute,
		Low:        0.10,
		LowWeekly:  0.02,
		Ask:        3 * time.Second,
		Up:         8 * time.Second,
		Probe:      45 * time.Second,
		Choose:     45 * time.Second,
		Probing:    60 * time.Second,
		Stop:       10 * time.Second,
		Scan:       5 * time.Second,
		NewestKept: 24 * time.Hour,
	}
}

// PrimeLimits bound priming retries, leases, and timeouts.
type PrimeLimits struct {
	RetryDelays   []time.Duration
	Timeout       time.Duration
	CancelTimeout time.Duration
	InFlight      time.Duration
	FailureGuard  time.Duration
}

// DefaultPrimeLimits returns the standard starting values for weekly priming.
func DefaultPrimeLimits() PrimeLimits {
	return PrimeLimits{
		RetryDelays:   []time.Duration{time.Minute, 10 * time.Minute, time.Hour},
		Timeout:       3 * time.Minute,
		CancelTimeout: 15 * time.Second,
		InFlight:      4 * time.Minute,
		FailureGuard:  10 * time.Minute,
	}
}

// Spec parameterizes the shared pool for one provider (Antigravity or Codex).
type Spec struct {
	Provider            string
	DisplayName         string
	CommandName         string
	Agent               string
	RootEnv             string
	DefaultSubdir       string
	Groups              []string
	GroupForModel       func(model string) string
	GroupLabel          func(group string) string
	GroupShort          func(group string) string
	GroupModels         map[string][]string
	PrimeModel          func(group string) string
	QuotaReadable       func() bool
	QuotaUnreadableNote string
	QuotaSourceName     string
	RunningJobs         func() (map[string][]RunningJob, error)
	QuotaLimits         *QuotaLimits
	GetQuotaLimits      func() QuotaLimits
	PrimeLimits         *PrimeLimits
	GetPrimeLimits      func() PrimeLimits
	// Notify sends desktop notifications; nil falls back to Notifier.
	Notify func(title, body string)
	// RemoveDir deletes a pool-managed account folder. Nil uses os.RemoveAll.
	RemoveDir func(dir string) error
	// HistoryMaxBytes bounds quota-history.jsonl; nil uses quotaHistoryMaxBytes.
	HistoryMaxBytes *int64
}

func (s *Spec) quotaReadable() bool {
	if s == nil || s.QuotaReadable == nil {
		return false
	}
	return s.QuotaReadable()
}

func (s *Spec) limits() QuotaLimits {
	if s != nil && s.GetQuotaLimits != nil {
		return s.GetQuotaLimits()
	}
	if s != nil && s.QuotaLimits != nil {
		return *s.QuotaLimits
	}
	return DefaultQuotaLimits()
}

func (s *Spec) pLimits() PrimeLimits {
	if s != nil && s.GetPrimeLimits != nil {
		return s.GetPrimeLimits()
	}
	if s != nil && s.PrimeLimits != nil {
		return *s.PrimeLimits
	}
	return DefaultPrimeLimits()
}

func (s *Spec) groupOf(model string) string {
	if s != nil && s.GroupForModel != nil {
		return s.GroupForModel(model)
	}
	if s != nil && len(s.Groups) > 0 {
		return s.Groups[0]
	}
	return ""
}

func (s *Spec) groupLabel(group string) string {
	if s != nil && s.GroupLabel != nil {
		return s.GroupLabel(group)
	}
	return group
}

func (s *Spec) groupShort(group string) string {
	if s != nil && s.GroupShort != nil {
		return s.GroupShort(group)
	}
	return group
}

func (s *Spec) primeModel(group string) string {
	if s != nil && s.PrimeModel != nil {
		return s.PrimeModel(group)
	}
	return ""
}

func (s *Spec) runningJobs() (map[string][]RunningJob, error) {
	if s != nil && s.RunningJobs != nil {
		return s.RunningJobs()
	}
	return RunningJobsForAgent(s.Agent, s.groupOf)
}

func (s *Spec) sourceName() string {
	if s != nil && s.QuotaSourceName != "" {
		return s.QuotaSourceName
	}
	if s != nil && s.Provider != "" {
		return s.Provider
	}
	return "provider"
}

func (s *Spec) historyMaxBytes() int64 {
	if s != nil && s.HistoryMaxBytes != nil {
		return *s.HistoryMaxBytes
	}
	return defaultQuotaHistoryMaxBytes
}
