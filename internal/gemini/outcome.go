package gemini

import (
	"bufio"
	"encoding/json"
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

// StartupCause identifies a known peeragent-side failure to start or open an
// agy session, so callers can present a specific safe message without passing
// raw provider output through.
type StartupCause string

const (
	CauseMissingCLI     StartupCause = "missing_cli"
	CauseStartFailed    StartupCause = "start_failed"
	CauseVersionTooOld  StartupCause = "version_too_old"
	CauseStartupTimeout StartupCause = "startup_timeout"
)

// Outcome is the verdict on one attempt.
type Outcome struct {
	Kind  Kind
	Cause StartupCause
	// Failure is a typed failure cause carried to result.Failure (for example
	// local_stall); empty for ordinary provider failures.
	Failure string
	// Message says what stopped the attempt, safe to show and to keep in a
	// result: the stop's own first line, or a plain statement, with any
	// account address, credential and link query taken out.
	Message string
	// ResetsAt is when a quota hold ends: agy's reset, or quotaHoldDefault
	// after the stop when it named none.
	ResetsAt time.Time
	// ResetFrom says where ResetsAt came from (ResetFrom...): a quota stop
	// that named no reset holds for quotaHoldDefault.
	ResetFrom string
	// QuotaGroup is the group a quota stop holds.
	QuotaGroup string
	RetryDelay time.Duration
	// VerificationURL is Google's whole verification link. It carries a
	// short-lived sign-in challenge: keep it only in private files. Message
	// never carries it whole.
	VerificationURL string
}

// Where a quota stop's reset came from.
const (
	// ResetFromStop: the stop's own words, the report agy streamed or its
	// JSON-RPC error.
	ResetFromStop = "stop"
	// ResetFromDiagnostics: agy's record of the stop, its executor error, its
	// stderr or the newest line of its log that names a reset.
	ResetFromDiagnostics = "diagnostics"
	// ResetFromDefault: nothing named a reset; the hold is quotaHoldDefault.
	ResetFromDefault = "default"
)

// ResetObserved says a quota stop's reset is one agy named, in its stop or its
// diagnostics, as against the default hold: only an observed reset says when
// the account's quota comes back.
func (o Outcome) ResetObserved() bool {
	return o.Kind == KindQuota && (o.ResetFrom == ResetFromStop || o.ResetFrom == ResetFromDiagnostics)
}

// turnEvidence is what one attempt left to classify. Text is the agent's own
// words this turn; ErrorReport is the stop agy appended to them ("⚠ ..."),
// kept out of Text.
type turnEvidence struct {
	// RPCError is a JSON-RPC error answered at any step of the attempt.
	RPCError *rpcError
	// StopReason is session/prompt's answer; empty when it never answered.
	StopReason string
	// Usage says the prompt's answer reported token usage. agy 1.5.21 leaves
	// it out of a turn that failed.
	Usage       bool
	ErrorReport string
	Text        string
	ToolCalls   int
	Stderr      string
	// LogPath is agy's log of this attempt: its record of the turn's failure
	// ("agent executor error: ..."), a quota reset, a verification link.
	LogPath string
	Model   string
}

// beforeWork says the attempt streamed no tool call and no agent text besides
// the error itself, so the same prompt can start again anywhere.
func (e turnEvidence) beforeWork() bool {
	return e.ToolCalls == 0 && strings.TrimSpace(e.Text) == ""
}

const authRequiredCode = -32000

// stopWords is what is known of a stop: text to classify by (never shown),
// the line to show, and the words in which agy named the stop itself.
type stopWords struct {
	text  string
	shown string
	own   string
}

// classify reads how the attempt ended. A typed answer decides first: a
// JSON-RPC error, or the prompt's stop reason. A turn that ended end_turn is
// a stop only when agy said so in more than text an agent could also write: a
// trailing report that agy's log records as the turn's failure, or that came
// with an answer reporting no usage, as agy's failed turns do.
func classify(e turnEvidence, now time.Time) Outcome {
	if e.RPCError != nil && e.RPCError.Code == authRequiredCode {
		return Outcome{Kind: KindSignIn, Message: safeLine(e.RPCError.Message)}
	}
	executor := executorError(e.LogPath, e.Stderr)
	words := stopWords{text: joinText(e.ErrorReport, executor), shown: reportLine(e.ErrorReport), own: e.ErrorReport}
	if e.RPCError != nil {
		words.text = joinText(e.RPCError.text(), words.text)
		words.own = joinText(e.RPCError.text(), words.own)
		if words.shown == "" {
			words.shown = firstLine(e.RPCError.Message)
		}
	}
	if words.shown == "" {
		words.shown = executorLine(executor)
	}
	if e.RPCError == nil {
		switch e.StopReason {
		case "refusal":
			// agy maps only the model service's QUOTA_EXHAUSTED to refusal.
			return quotaOutcome(e, words, now)
		case "max_tokens":
			return Outcome{Kind: KindOutputLimit, Message: "Antigravity stopped at the model's output limit"}
		case "cancelled":
			return Outcome{Kind: KindInterrupted, Message: "Antigravity cancelled the turn"}
		case "end_turn":
			failed := executor != "" || !e.Usage
			switch {
			case e.ErrorReport != "" && failed:
			case e.ErrorReport == "" && executor != "" && !e.Usage:
			case strings.TrimSpace(e.Text+e.ErrorReport) == "" && e.ToolCalls == 0:
				if words.text == "" {
					// Nothing streamed and nothing logged: stderr may still say why.
					if outcome := classifyDiagnostic(e, strings.TrimSpace(e.Stderr), now); outcome.Kind != KindFailed {
						return outcome
					}
					return failedOutcome("Antigravity ended the turn without a reply", e.Stderr)
				}
			default:
				return Outcome{Kind: KindSuccess}
			}
		case "":
		default:
			words.text = joinText(words.text, "Antigravity ended the turn: "+e.StopReason)
			if words.shown == "" {
				words.shown = "Antigravity ended the turn: " + e.StopReason
			}
		}
	}
	if words.text == "" {
		words.text = strings.TrimSpace(e.Stderr)
		words.shown = firstLine(words.text)
	}
	return diagnose(e, words, now)
}

// classifyDiagnostic classifies a stop from text alone, such as agy's stderr.
func classifyDiagnostic(e turnEvidence, text string, now time.Time) Outcome {
	return diagnose(e, stopWords{text: text, shown: firstLine(text), own: text}, now)
}

func diagnose(e turnEvidence, w stopWords, now time.Time) Outcome {
	text, shown := w.text, safeLine(w.shown)
	switch {
	case isQuotaDiagnostic(text):
		return quotaOutcome(e, w, now)
	case brokenConversation.MatchString(text):
		message := "Antigravity's saved conversation can no longer be sent to the model; start a fresh session"
		if shown != "" {
			message += ": " + shown
		}
		return Outcome{Kind: KindBrokenConversation, Message: message}
	case isVerificationDiagnostic(text):
		return verificationOutcome(e, text)
	case isAuthDiagnostic(text):
		if shown == "" {
			shown = "Antigravity needs signing in again"
		}
		return Outcome{Kind: KindSignIn, Message: shown}
	case isBusyDiagnostic(text):
		if shown == "" {
			shown = "Antigravity is busy"
		}
		return Outcome{Kind: KindBusy, Message: shown, RetryDelay: positiveDuration(retryDelay, text)}
	case text == "":
		return Outcome{Kind: KindFailed, Message: "Antigravity stopped before the turn ended"}
	default:
		if shown == "" {
			shown = "Antigravity stopped the turn with an error"
		}
		return Outcome{Kind: KindFailed, Message: shown}
	}
}

// quotaOutcome holds the model's group until the reset agy named: in the
// stop's own words, then its executor error, its stderr, and the newest line
// of its log that names one.
func quotaOutcome(e turnEvidence, w stopWords, now time.Time) Outcome {
	message := safeLine(w.shown)
	if message == "" {
		message = "Antigravity quota reached"
	}
	from := ResetFromStop
	at, ok := resetAt(w.own, now)
	if !ok {
		from = ResetFromDiagnostics
		at, ok = resetAt(w.text, now)
	}
	if !ok {
		at, ok = resetAt(e.Stderr, now)
	}
	if !ok {
		at, ok = newestReset(e.LogPath, now)
	}
	if !ok {
		at, from = now.Add(quotaHoldDefault), ResetFromDefault
	}
	return Outcome{Kind: KindQuota, Message: message, ResetsAt: at.UTC(), ResetFrom: from, QuotaGroup: QuotaGroup(e.Model)}
}

// verificationOutcome names where Google's link is without showing it: its
// query is a sign-in challenge.
func verificationOutcome(e turnEvidence, text string) Outcome {
	link, where := verificationURL(text), "this job's transcript (metadata.log_path)"
	if link == "" {
		for _, line := range logLines(e.LogPath, "validation_url") {
			if link = verificationURL(line); link != "" {
				where = "agy's log (metadata.agent_log_path)"
				break
			}
		}
	}
	message := "Google wants this account verified before it continues"
	if link != "" {
		message += "; open the verification link in " + where + ", or sign in to agy again"
	} else {
		message += "; sign in to agy again"
	}
	return Outcome{Kind: KindVerification, Message: message, VerificationURL: link}
}

func failedOutcome(message, stderr string) Outcome {
	if line := safeLine(firstLine(stderr)); line != "" {
		message += ": " + line
	}
	return Outcome{Kind: KindFailed, Message: message}
}

// Status names a gRPC error carries; agy writes "STATUS (code NNN): message".
const statusNames = `CANCELLED|UNKNOWN|INVALID_ARGUMENT|DEADLINE_EXCEEDED|NOT_FOUND|ALREADY_EXISTS|PERMISSION_DENIED|RESOURCE_EXHAUSTED|FAILED_PRECONDITION|ABORTED|OUT_OF_RANGE|UNIMPLEMENTED|INTERNAL|UNAVAILABLE|DATA_LOSS|UNAUTHENTICATED`

// goDuration is a Go duration as agy prints it ("4m42s", "696.0559s").
const goDuration = `(?:\d+(?:\.\d+)?(?:ns|us|µs|μs|ms|h|m|s))+`

// executorMarker leads agy's log line for a turn that failed:
// "agent executor error: generating and executing: transport error
// (ResourceExhausted, HTTP 429): ...: RESOURCE_EXHAUSTED (code 429): ...".
const executorMarker = "agent executor error:"

var (
	// warningLine is agy 1.5's report of a failed turn, streamed as one agent
	// message "\n⚠ %s\n" before the prompt answers end_turn.
	warningLine = regexp.MustCompile(`^⚠\x{FE0F}?`)
	// statusLine is an older report: a gRPC status, or the harness's
	// "Error 429, Message: ", possibly followed by the HTTP body.
	statusLine         = regexp.MustCompile(`^(?:(?:API )?[Ee]rror:\s*)?(?:(?:` + statusNames + `) \(code \d{3}\): |Error \d{3}, Message: |Agent execution terminated due to error)`)
	statusCode         = regexp.MustCompile(`\b(?:` + statusNames + `) \(code \d{3}\): `)
	quotaReason        = regexp.MustCompile(`"reason"\s*:\s*"QUOTA_EXHAUSTED"|\breason:QUOTA_EXHAUSTED\b|\bQUOTA_EXHAUSTED\b`)
	brokenConversation = regexp.MustCompile("INVALID_THINKING_SIGNATURE|messages\\.\\d+\\.content\\.\\d+(?:\\.thinking\\.signature: Field required|: Invalid `signature` in `thinking` block)")
	resetTimestamp     = regexp.MustCompile(`"quotaResetTimeStamp"\s*:\s*"([^"\s]+)"|\bquotaResetTimeStamp:([^\s\],}]+)`)
	resetDelay         = regexp.MustCompile(`"quotaResetDelay"\s*:\s*"(` + goDuration + `)"|\bquotaResetDelay:(` + goDuration + `)(?:[\s\],}]|$)`)
	retryDelay         = regexp.MustCompile(`"retryDelay"\s*:\s*"(` + goDuration + `)"|\bretryDelay:(` + goDuration + `)(?:[\s\],}]|$)`)
	resetsIn           = regexp.MustCompile(`(?i)\bresets in (` + goDuration + `)(?:[^\w.]|\.(?:\D|$)|$)`)
	validationURL      = regexp.MustCompile(`"validation_url"\s*:\s*("(?:[^"\\]|\\.)*")|\bvalidation_url:([^\s\],}]+)`)
	serverErrorStatus  = regexp.MustCompile(`\(code 5\d\d\)|Error 5\d\d, |HTTP 5\d\d\b`)
)

// trailingReport splits the text after the last tool call into the agent's
// words and the report agy appended to them: a last line led by agy's warning
// sign, or the last line or chunk led by a gRPC status and everything after
// it. Lines are read across chunks, however agy split them; chunkStart is
// where the last chunk with any text began, since an older agy appended its
// report to the agent's words without a newline.
func trailingReport(segment string, chunkStart int) (words, report string) {
	trimmed := strings.TrimRight(segment, " \t\r\n")
	start := strings.LastIndexByte(trimmed, '\n') + 1
	if warningLine.MatchString(strings.TrimLeft(trimmed[start:], " \t")) {
		return segment[:start], segment[start:]
	}
	for end := len(trimmed); end > 0; {
		start := strings.LastIndexByte(trimmed[:end], '\n') + 1
		if chunkStart > start && chunkStart < end && statusLine.MatchString(trimmed[chunkStart:end]) {
			return segment[:chunkStart], segment[chunkStart:]
		}
		if statusLine.MatchString(strings.TrimLeft(trimmed[start:end], " \t")) {
			return segment[:start], segment[start:]
		}
		end = start - 1
	}
	return segment, ""
}

// reportLine is a report's first line without agy's warning sign.
func reportLine(report string) string {
	line := firstLine(report)
	if loc := warningLine.FindStringIndex(line); loc != nil {
		line = strings.TrimSpace(line[loc[1]:])
	}
	return line
}

// executorError is agy's record of why the turn failed: the text after the
// last executor error line in its log for this attempt, else in its stderr.
// Each attempt has its own log, and agy logs other errors at every start
// (not being signed in to some service), so nothing else is read.
func executorError(logPath, stderr string) string {
	lines := logLines(logPath, executorMarker)
	if len(lines) == 0 {
		for _, line := range strings.Split(stderr, "\n") {
			if strings.Contains(line, executorMarker) {
				lines = append(lines, line)
			}
		}
	}
	if len(lines) == 0 {
		return ""
	}
	line := lines[len(lines)-1]
	return strings.TrimSpace(line[strings.Index(line, executorMarker)+len(executorMarker):])
}

// executorLine is what an executor error may show: the provider's message
// after its status, never the log line around it.
func executorLine(executor string) string {
	locs := statusCode.FindAllStringIndex(executor, -1)
	if len(locs) == 0 {
		return ""
	}
	last := locs[len(locs)-1]
	return strings.TrimSpace(executor[last[0]:])
}

func isQuotaDiagnostic(text string) bool {
	lower := strings.ToLower(text)
	return quotaReason.MatchString(text) ||
		strings.Contains(lower, "quota reached") ||
		strings.Contains(lower, "quota exceeded") ||
		strings.Contains(lower, "quota exhausted") ||
		strings.Contains(lower, "usage limit") ||
		strings.Contains(lower, "credits balance is too low")
}

func isVerificationDiagnostic(text string) bool {
	return strings.Contains(text, "VALIDATION_REQUIRED") || strings.Contains(strings.ToLower(text), "verify your account")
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
		strings.Contains(lower, "resource has been exhausted") ||
		strings.Contains(lower, "at capacity") ||
		strings.Contains(lower, "overloaded") ||
		strings.Contains(lower, "service unavailable") ||
		strings.Contains(lower, "try again later")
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

var quotaLogMarkers = []string{"quota_exhausted", "quota reached", "quotareset", "retrydelay", "resets in"}

// newestReset reads the reset from the newest log line that names one, so an
// earlier, retried stop's delay never stands for the last one.
func newestReset(logPath string, now time.Time) (time.Time, bool) {
	lines := logLines(logPath, quotaLogMarkers...)
	for i := len(lines) - 1; i >= 0; i-- {
		if at, ok := resetAt(lines[i], now); ok {
			return at, true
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

// verificationURL accepts only Google's own https sign-in pages, with no user
// in the link.
func verificationURL(text string) string {
	raw := matched(validationURL, text)
	if strings.HasPrefix(raw, `"`) {
		// A JSON string: Go writes & as & in one.
		if json.Unmarshal([]byte(raw), &raw) != nil {
			return ""
		}
	}
	if raw == "" || strings.ContainsFunc(raw, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		return ""
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme != "https" || parsed.Host != "accounts.google.com" || parsed.User != nil {
		return ""
	}
	return raw
}

const (
	logLineLimit    = 16 * 1024
	logLinesKept    = 20
	logLineMaxBytes = 1 << 20
)

// logLines returns, oldest first, the last lines of agy's attempt log that
// contain one of the markers, matched without regard to case. Overlong lines
// are skipped, and each kept line is cut short.
func logLines(path string, markers ...string) []string {
	if path == "" {
		return nil
	}
	file, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer file.Close()
	lowered := make([]string, len(markers))
	for i, marker := range markers {
		lowered[i] = strings.ToLower(marker)
	}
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
				return kept
			}
		} else if hasMarker(line, lowered) {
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
			return kept
		}
	}
}

func hasMarker(line []byte, markers []string) bool {
	lower := strings.ToLower(string(line))
	for _, marker := range markers {
		if strings.Contains(lower, marker) {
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

var (
	webLink     = regexp.MustCompile(`\b[a-zA-Z][a-zA-Z0-9+.-]*://[^\s"'<>]+`)
	mailAddress = regexp.MustCompile(`[A-Za-z0-9._%+-]+@[A-Za-z0-9-]+(?:\.[A-Za-z0-9-]+)+`)
	credential  = regexp.MustCompile(`(?i)\bbearer\s+[A-Za-z0-9._~+/=-]+|\bya29\.[A-Za-z0-9._~+/=-]+|\b1//[A-Za-z0-9._~+/=-]{10,}|\b((?:access|refresh|id)_token|token|api_?key|password|secret)(["']?\s*[:=]\s*["']?)[A-Za-z0-9._~+/=-]{16,}`)
)

// safeText takes out of provider text what could name or open an account: an
// address, a credential, and a link's user, query and fragment (its host and
// path stay). Classification reads the raw text; whatever a result keeps or
// prints goes through here.
func safeText(text string) string {
	text = webLink.ReplaceAllStringFunc(text, func(link string) string {
		parsed, err := url.Parse(link)
		if err != nil {
			return "<link>"
		}
		return parsed.Scheme + "://" + parsed.Host + parsed.EscapedPath()
	})
	text = mailAddress.ReplaceAllString(text, "<account>")
	return credential.ReplaceAllStringFunc(text, func(found string) string {
		if groups := credential.FindStringSubmatch(found); groups[1] != "" {
			return groups[1] + groups[2] + "<hidden>"
		}
		return "<hidden>"
	})
}

// safeLine is one line of provider text, safe to show, at most 500 runes.
func safeLine(text string) string {
	line := []rune(safeText(firstLine(text)))
	if len(line) > 500 {
		return string(line[:499]) + "…"
	}
	return string(line)
}
