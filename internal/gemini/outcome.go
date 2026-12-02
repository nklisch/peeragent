package gemini

import (
	"bufio"
	"errors"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"
)

// Kind says how an attempt ended, in the terms an account pool acts on.
type Kind string

const (
	KindSuccess Kind = "success"
	// KindQuota: the account's quota for the model's group is spent until
	// Outcome.ResetsAt.
	KindQuota Kind = "quota"
	// KindSignIn: the account needs signing in again.
	KindSignIn Kind = "sign_in"
	// KindVerification: Google wants the account verified at
	// Outcome.VerificationURL.
	KindVerification Kind = "verification"
	// KindBusy: the service is busy or refused for a while; Outcome.RetryDelay
	// is its explicit retry delay, zero when it named none.
	KindBusy Kind = "busy"
	// KindBrokenConversation: the saved conversation can no longer be sent to
	// the model; a fresh conversation on the same account works.
	KindBrokenConversation Kind = "broken_conversation"
	KindOutputLimit        Kind = "output_limit"
	KindInterrupted        Kind = "interrupted"
	KindFailed             Kind = "failed"
)

// Quota groups: on Antigravity an account's Gemini models share one quota and
// every non-Google model it serves (Claude, GPT) shares another.
const (
	QuotaGroupGemini    = "gemini"
	QuotaGroupNonGoogle = "non-google"
)

// QuotaGroup names the quota a model draws on. agy's default model is Gemini.
func QuotaGroup(model string) string {
	model = strings.ToLower(strings.TrimSpace(model))
	if model == "" || strings.HasPrefix(model, "gemini") {
		return QuotaGroupGemini
	}
	return QuotaGroupNonGoogle
}

// quotaHoldDefault is how long a quota stop that names no reset holds its
// group. A starting value: too short costs one quick refused attempt, too long
// idles an account.
const quotaHoldDefault = time.Hour

// Outcome is the verdict on one attempt.
type Outcome struct {
	Kind Kind
	// Message is the stop's own words (its first line), or a plain statement
	// when agy said nothing.
	Message string
	// ResetsAt is when a quota hold ends: agy's reset, or quotaHoldDefault
	// after the stop when it named none.
	ResetsAt time.Time
	// QuotaGroup is the group a quota stop holds.
	QuotaGroup      string
	RetryDelay      time.Duration
	VerificationURL string
}

// turnEvidence is what one attempt left to classify. Text is the agent's own
// words this turn; ErrorReport is the trailing message agy writes when a turn
// fails ("RESOURCE_EXHAUSTED (code 429): ..."), kept out of Text.
type turnEvidence struct {
	// RPCError is a JSON-RPC error answered at any step of the attempt.
	RPCError *rpcError
	// StopReason is session/prompt's answer; empty when it never answered.
	StopReason  string
	ErrorReport string
	Text        string
	ToolCalls   int
	Stderr      string
	// LogPath is agy's log of this attempt, read only for what the stream
	// lacked (a quota reset, a verification link).
	LogPath string
	Model   string
}

// beforeWork says the attempt streamed no tool call and no agent text besides
// the error itself, so the same prompt can start again anywhere.
func (e turnEvidence) beforeWork() bool {
	return e.ToolCalls == 0 && strings.TrimSpace(e.Text) == ""
}

const authRequiredCode = -32000

func classify(e turnEvidence, now time.Time) Outcome {
	if e.RPCError != nil && e.RPCError.Code == authRequiredCode {
		return Outcome{Kind: KindSignIn, Message: firstLine(e.RPCError.Message)}
	}
	diagnostic := e.ErrorReport
	if e.RPCError != nil {
		diagnostic = joinText(diagnostic, e.RPCError.text())
	}
	switch e.StopReason {
	case "refusal":
		// agy maps only the model service's QUOTA_EXHAUSTED to refusal.
		return quotaOutcome(e, diagnostic, now)
	case "end_turn":
		if diagnostic == "" {
			if strings.TrimSpace(e.Text) == "" && e.ToolCalls == 0 {
				return failedOutcome("Antigravity ended the turn without a reply", e.Stderr)
			}
			return Outcome{Kind: KindSuccess}
		}
	case "max_tokens":
		return Outcome{Kind: KindOutputLimit, Message: "Antigravity stopped at the model's output limit"}
	case "cancelled":
		return Outcome{Kind: KindInterrupted, Message: "Antigravity cancelled the turn"}
	case "":
	default:
		diagnostic = joinText(diagnostic, "Antigravity ended the turn: "+e.StopReason)
	}
	if diagnostic == "" {
		diagnostic = strings.TrimSpace(e.Stderr)
	}
	return classifyDiagnostic(e, diagnostic, now)
}

func classifyDiagnostic(e turnEvidence, text string, now time.Time) Outcome {
	switch {
	case isQuotaDiagnostic(text):
		return quotaOutcome(e, text, now)
	case brokenConversation.MatchString(text):
		return Outcome{Kind: KindBrokenConversation, Message: "Antigravity's saved conversation can no longer be sent to the model; start a fresh session: " + firstLine(text)}
	case strings.Contains(text, "VALIDATION_REQUIRED"):
		link := verificationURL(text)
		if link == "" {
			link = verificationURL(logLines(e.LogPath, "validation_url"))
		}
		message := "Google wants this account verified before it continues"
		if link != "" {
			message += ": " + link
		}
		return Outcome{Kind: KindVerification, Message: message, VerificationURL: link}
	case isAuthDiagnostic(text):
		return Outcome{Kind: KindSignIn, Message: firstLine(text)}
	case isBusyDiagnostic(text):
		return Outcome{Kind: KindBusy, Message: firstLine(text), RetryDelay: positiveDuration(retryDelay, text)}
	case text == "":
		return Outcome{Kind: KindFailed, Message: "Antigravity stopped before the turn ended"}
	default:
		return Outcome{Kind: KindFailed, Message: firstLine(text)}
	}
}

// quotaOutcome holds the model's group until the reset agy named in the stop,
// its stderr, or its log, in that order.
func quotaOutcome(e turnEvidence, text string, now time.Time) Outcome {
	message := firstLine(text)
	if message == "" {
		message = "Antigravity quota reached"
	}
	at, ok := resetAt(text, now)
	if !ok {
		at, ok = resetAt(e.Stderr, now)
	}
	if !ok {
		at, ok = resetAt(logLines(e.LogPath, quotaLogMarkers...), now)
	}
	if !ok {
		at = now.Add(quotaHoldDefault)
	}
	return Outcome{Kind: KindQuota, Message: message, ResetsAt: at.UTC(), QuotaGroup: QuotaGroup(e.Model)}
}

func failedOutcome(message, stderr string) Outcome {
	if line := firstLine(stderr); line != "" {
		message += ": " + line
	}
	return Outcome{Kind: KindFailed, Message: message}
}

// Status names a gRPC error carries; agy writes "STATUS (code NNN): message".
const statusNames = `CANCELLED|UNKNOWN|INVALID_ARGUMENT|DEADLINE_EXCEEDED|NOT_FOUND|ALREADY_EXISTS|PERMISSION_DENIED|RESOURCE_EXHAUSTED|FAILED_PRECONDITION|ABORTED|OUT_OF_RANGE|UNIMPLEMENTED|INTERNAL|UNAVAILABLE|DATA_LOSS|UNAUTHENTICATED`

// goDuration is a Go duration as agy prints it ("4m42s", "696.0559s").
const goDuration = `(?:\d+(?:\.\d+)?(?:ns|us|µs|μs|ms|h|m|s))+`

var (
	// A failed turn's report leads with agy's warning sign or an error label,
	// then the stop: a status line ("RESOURCE_EXHAUSTED (code 429): "), the
	// harness's older "Error 429, Message: ", or agy's own words ("⚠
	// Third-party quota reached. ... Resets in 123h22m24s.", as agy 1.5.21
	// streams an Opus quota stop with end_turn).
	errorReportStart   = regexp.MustCompile(`^(?:⚠\x{FE0F}?\s*)?(?:(?:API )?[Ee]rror:\s*)?(?:(?:` + statusNames + `) \(code \d{3}\): |Error \d{3}, Message: |Agent execution terminated due to error|(?:[\w-]+ )?[Qq]uota reached|You are not logged into Antigravity|Authentication required)`)
	quotaReason        = regexp.MustCompile(`"reason"\s*:\s*"QUOTA_EXHAUSTED"|\breason:QUOTA_EXHAUSTED\b|\bQUOTA_EXHAUSTED\b`)
	brokenConversation = regexp.MustCompile("INVALID_THINKING_SIGNATURE|messages\\.\\d+\\.content\\.\\d+(?:\\.thinking\\.signature: Field required|: Invalid `signature` in `thinking` block)")
	resetTimestamp     = regexp.MustCompile(`"quotaResetTimeStamp"\s*:\s*"([^"\s]+)"|\bquotaResetTimeStamp:([^\s\],}]+)`)
	resetDelay         = regexp.MustCompile(`"quotaResetDelay"\s*:\s*"(` + goDuration + `)"|\bquotaResetDelay:(` + goDuration + `)`)
	retryDelay         = regexp.MustCompile(`"retryDelay"\s*:\s*"(` + goDuration + `)"|\bretryDelay:(` + goDuration + `)`)
	resetsIn           = regexp.MustCompile(`(?i)\bresets in (` + goDuration + `)`)
	validationURL      = regexp.MustCompile(`"validation_url"\s*:\s*"([^"]+)"|\bvalidation_url:(\S+)`)
	serverErrorStatus  = regexp.MustCompile(`\(code 5\d\d\)|Error 5\d\d, |HTTP 5\d\d\b`)
)

// errorReport finds the report agy streams as a failed turn's last message:
// the last chunk, or the text after the last tool call, starting with an error
// status. An agent's reply that only quotes one later in its text is not one.
func errorReport(lastChunk, lastSegment string) string {
	for _, candidate := range []string{lastSegment, lastChunk} {
		text := strings.TrimSpace(candidate)
		if text != "" && errorReportStart.MatchString(text) {
			return text
		}
	}
	return ""
}

func isQuotaDiagnostic(text string) bool {
	lower := strings.ToLower(text)
	return quotaReason.MatchString(text) ||
		strings.Contains(lower, "quota reached") ||
		strings.Contains(lower, "quota exceeded") ||
		strings.Contains(lower, "quota exhausted") ||
		strings.Contains(lower, "usage limit")
}

func isAuthDiagnostic(text string) bool {
	lower := strings.ToLower(text)
	return strings.Contains(lower, "authentication required") ||
		strings.Contains(lower, "authentication timed out") ||
		strings.Contains(lower, "not logged into antigravity") ||
		strings.Contains(lower, "login required") ||
		strings.Contains(text, "UNAUTHENTICATED") ||
		strings.Contains(text, "(code 401)") ||
		strings.Contains(text, "Error 401, ")
}

// A 429 without a quota reason, a 5xx, or a 403 that is not a verification is
// the service turning the account away for a while.
func isBusyDiagnostic(text string) bool {
	lower := strings.ToLower(text)
	return strings.Contains(text, "RESOURCE_EXHAUSTED") ||
		strings.Contains(text, "(code 429)") ||
		strings.Contains(text, "Error 429, ") ||
		strings.Contains(text, "PERMISSION_DENIED") ||
		serverErrorStatus.MatchString(text) ||
		strings.Contains(text, "UNAVAILABLE (code") ||
		strings.Contains(lower, "at capacity") ||
		strings.Contains(lower, "model overloaded") ||
		strings.Contains(lower, "overloaded") ||
		strings.Contains(lower, "service unavailable")
}

// resetAt reads a quota reset: Google's timestamp while it lies ahead, else
// the reset delay, the retry delay, then "Resets in".
func resetAt(text string, now time.Time) (time.Time, bool) {
	if text == "" {
		return time.Time{}, false
	}
	if value := matched(resetTimestamp, text); value != "" {
		if at, err := time.Parse(time.RFC3339Nano, value); err == nil && at.After(now) {
			return at, true
		}
	}
	for _, pattern := range []*regexp.Regexp{resetDelay, retryDelay, resetsIn} {
		if d := positiveDuration(pattern, text); d > 0 {
			return now.Add(d), true
		}
	}
	return time.Time{}, false
}

func positiveDuration(pattern *regexp.Regexp, text string) time.Duration {
	value := matched(pattern, text)
	if value == "" {
		return 0
	}
	// Go accepts both micro signs; normalise the Greek one it does not.
	d, err := time.ParseDuration(strings.ReplaceAll(strings.ToLower(value), "μs", "µs"))
	if err != nil || d <= 0 {
		return 0
	}
	return d
}

// matched returns the first non-empty group: each pattern has one group per
// spelling (a JSON body field, or Go's map rendering).
func matched(pattern *regexp.Regexp, text string) string {
	groups := pattern.FindStringSubmatch(text)
	for i := 1; i < len(groups); i++ {
		if groups[i] != "" {
			return groups[i]
		}
	}
	return ""
}

// verificationURL accepts only Google's own https sign-in pages.
func verificationURL(text string) string {
	raw := matched(validationURL, text)
	if raw == "" || strings.ContainsFunc(raw, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		return ""
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme != "https" || parsed.Host != "accounts.google.com" {
		return ""
	}
	return raw
}

var quotaLogMarkers = []string{"QUOTA_EXHAUSTED", "quota reached", "quotaReset", "retryDelay", "Resets in"}

const (
	logLineLimit    = 16 * 1024
	logLinesKept    = 20
	logLineMaxBytes = 1 << 20
)

// logLines returns the last lines of agy's attempt log that contain one of the
// markers. Overlong lines are skipped, and each kept line is cut short.
func logLines(path string, markers ...string) string {
	if path == "" {
		return ""
	}
	file, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer file.Close()
	reader := bufio.NewReaderSize(file, 64*1024)
	var kept []string
	for {
		line, err := reader.ReadSlice('\n')
		if errors.Is(err, bufio.ErrBufferFull) {
			// Skip the rest of an overlong line.
			skipped := len(line)
			for errors.Is(err, bufio.ErrBufferFull) && skipped < logLineMaxBytes {
				line, err = reader.ReadSlice('\n')
				skipped += len(line)
			}
			if errors.Is(err, bufio.ErrBufferFull) {
				return strings.Join(kept, "\n")
			}
		} else if hasMarker(line, markers) {
			text := string(line)
			if len(text) > logLineLimit {
				text = text[:logLineLimit]
			}
			kept = append(kept, strings.TrimRight(text, "\r\n"))
			if len(kept) > logLinesKept {
				kept = kept[1:]
			}
		}
		if err != nil {
			// io.EOF, or a read error: what was kept is all there is.
			return strings.Join(kept, "\n")
		}
	}
}

func hasMarker(line []byte, markers []string) bool {
	for _, marker := range markers {
		if strings.Contains(string(line), marker) {
			return true
		}
	}
	return false
}

func firstLine(text string) string {
	text = strings.TrimSpace(text)
	if i := strings.IndexByte(text, '\n'); i >= 0 {
		text = strings.TrimSpace(text[:i])
	}
	return text
}

func joinText(parts ...string) string {
	var kept []string
	for _, part := range parts {
		if part = strings.TrimSpace(part); part != "" {
			kept = append(kept, part)
		}
	}
	return strings.Join(kept, "\n")
}
