package gemini

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var fixtureNow = time.Date(2026, 11, 21, 4, 25, 0, 0, time.UTC)

func textChunk(text string) string {
	data, _ := json.Marshal(map[string]any{"sessionId": "s", "update": map[string]any{
		"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": text}}})
	return string(data)
}

// toolCall is a tool call as ACP sends one: its content is an array, here a
// file edit's diff.
func toolCall(title string) string {
	data, _ := json.Marshal(map[string]any{"sessionId": "s", "update": map[string]any{
		"sessionUpdate": "tool_call", "toolCallId": "call-" + title, "title": title, "kind": "edit", "status": "in_progress",
		"content": []map[string]any{{"type": "diff", "path": "/work/" + title, "oldText": "before", "newText": "after"}}}})
	return string(data)
}

const usageUpdate = `{"sessionId":"s","update":{"sessionUpdate":"usage_update","used":9000,"size":1048576}}`

func newTurn(updates ...string) *turn {
	t := &turn{ctx: context.Background()}
	t.begin("s")
	for _, update := range updates {
		t.update(json.RawMessage(update))
	}
	return t
}

// transcript feeds a turn's updates to a turn and classifies how it ended.
func transcript(t *testing.T, stop turnEvidence, model string, updates ...string) (Outcome, turnEvidence) {
	t.Helper()
	turn := &turn{ctx: context.Background()}
	turn.begin("s")
	for _, update := range updates {
		turn.update(json.RawMessage(update))
	}
	evidence := turn.evidence(stop)
	evidence.Model = model
	return classify(evidence, fixtureNow), evidence
}

// Error reports as Antigravity 1.5 writes them, with the HTTP body it attaches.
const (
	quotaWithTimestamp = "RESOURCE_EXHAUSTED (code 429): Individual quota reached. Please upgrade your subscription to increase your limits. Resets in 11m36s.\nHTTP 429 Too Many Requests\n\n" +
		`{"error":{"code":429,"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","domain":"cloudcode-pa.googleapis.com","metadata":{"model":"gemini-4-neon-high","quotaResetDelay":"11m36.055910958s","quotaResetTimeStamp":"2026-11-21T04:36:37Z"},"reason":"QUOTA_EXHAUSTED"},{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"696.055910958s"}],"status":"RESOURCE_EXHAUSTED"}}`
	// A timestamp already past falls back to the delay.
	quotaWithDelay = "RESOURCE_EXHAUSTED (code 429): Individual quota reached.\nHTTP 429 Too Many Requests\n\n" +
		`{"error":{"code":429,"details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"42s"},{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"QUOTA_EXHAUSTED","metadata":{"quotaResetDelay":"11m36.055910958s","quotaResetTimeStamp":"1970-01-01T00:00:00Z"}}],"status":"RESOURCE_EXHAUSTED"}}`
	quotaWithRetryDelay = "Error 429, Message: Quota exhausted for test model., Status: RESOURCE_EXHAUSTED, Details: [map[@type:type.googleapis.com/google.rpc.RetryInfo retryDelay:42s] map[@type:type.googleapis.com/google.rpc.ErrorInfo domain:googleapis.com reason:QUOTA_EXHAUSTED]]"
	quotaResetsIn       = "RESOURCE_EXHAUSTED (code 429): Individual quota reached. Please upgrade your subscription to increase your limits. Resets in 4m42s."
	rateLimited         = "RESOURCE_EXHAUSTED (code 429): Resource has been exhausted (e.g. check quota).\nHTTP 429 Too Many Requests\n\n" +
		`{"error":{"code":429,"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"RATE_LIMIT_EXCEEDED"},{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"42s"}],"status":"RESOURCE_EXHAUSTED"}}`
	overloaded = "UNAVAILABLE (code 503): The model is overloaded. Please try again later."
	// An Opus quota stop exactly as agy 1.5.21 streamed it, ending end_turn.
	thirdPartyQuota = "\n⚠ Third-party quota reached. Please switch to Gemini models or upgrade your subscription to increase your limits. Resets in 123h22m24s.\n"
	verification    = "PERMISSION_DENIED (code 403): Verify your account to continue.\nHTTP 403 Forbidden\n\n" +
		`{"error":{"code":403,"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","domain":"cloudcode-pa.googleapis.com","metadata":{"validation_url":"https://accounts.google.com/v3/signin/continue?plt=fixture"},"reason":"VALIDATION_REQUIRED"}],"message":"Verify your account to continue.","status":"PERMISSION_DENIED"}}`
	badSignature = "INVALID_ARGUMENT (code 400): " + `{"type":"error","error":{"type":"invalid_request_error","message":"messages.1.content.0.thinking.signature: Field required"}}`
)

func TestFinishedTurnIsSuccessAndAnErrorAfterItIsNot(t *testing.T) {
	work := []string{textChunk("Reading the tree."), toolCall("Read file"), textChunk("All "), textChunk("done."), usageUpdate}
	outcome, evidence := transcript(t, turnEvidence{StopReason: "end_turn"}, "gemini-4-neon", work...)
	if outcome.Kind != KindSuccess || evidence.beforeWork() {
		t.Fatalf("clean turn: %+v before work %t", outcome, evidence.beforeWork())
	}
	// Negative control: the same turn, then the error agy writes as the last message.
	outcome, evidence = transcript(t, turnEvidence{StopReason: "end_turn"}, "gemini-4-neon", append(work, toolCall("Run tests"), textChunk(overloaded))...)
	if outcome.Kind != KindBusy || evidence.ErrorReport != overloaded || evidence.beforeWork() {
		t.Fatalf("trailing error: %+v %+v", outcome, evidence)
	}
	// The error can follow the agent's words with no tool call between.
	outcome, _ = transcript(t, turnEvidence{StopReason: "end_turn"}, "gemini-4-neon", textChunk("Let me look."), textChunk(overloaded))
	if outcome.Kind != KindBusy {
		t.Fatalf("error after text: %+v", outcome)
	}
	// A reply that quotes a quota notice in its own words is a reply.
	outcome, _ = transcript(t, turnEvidence{StopReason: "end_turn"}, "gemini-4-neon",
		textChunk("Usage Limit Reached\n\nYou have reached your current quota for this period; the log said "+quotaResetsIn))
	if outcome.Kind != KindSuccess {
		t.Fatalf("quoted notice: %+v", outcome)
	}
	// A turn that said and did nothing is not a success.
	if outcome, _ = transcript(t, turnEvidence{StopReason: "end_turn"}, "gemini-4-neon", usageUpdate); outcome.Kind != KindFailed {
		t.Fatalf("empty turn: %+v", outcome)
	}
}

func TestQuotaStopHoldsItsGroupUntilTheReset(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "agy-acp-1.log")
	if err := os.WriteFile(logPath, []byte("I1121 04:24:59.1 1 server.go:1] Starting ACP server\nE1121 04:25:00.1 1 errorreport.go:282] agent executor error: Individual quota reached. Resets in 2h0m1s.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		stop    turnEvidence
		updates []string
		logPath string
		model   string
		resets  time.Time
		group   string
	}{
		{"timestamp", turnEvidence{StopReason: "refusal"}, []string{textChunk(quotaWithTimestamp)}, "", "gemini-4-neon", time.Date(2026, 11, 21, 4, 36, 37, 0, time.UTC), QuotaGroupGemini},
		{"reset delay", turnEvidence{StopReason: "refusal"}, []string{textChunk(quotaWithDelay)}, "", "gemini-4-carbon", fixtureNow.Add(11*time.Minute + 36055910958*time.Nanosecond), QuotaGroupGemini},
		{"retry delay", turnEvidence{StopReason: "end_turn"}, []string{textChunk(quotaWithRetryDelay)}, "", "claude-opus-5-5", fixtureNow.Add(42 * time.Second), QuotaGroupNonGoogle},
		{"resets in", turnEvidence{StopReason: "end_turn"}, []string{toolCall("Edit"), textChunk(quotaResetsIn)}, "", "claude-opus-5-5", fixtureNow.Add(4*time.Minute + 42*time.Second), QuotaGroupNonGoogle},
		{"as agy streams an Opus stop", turnEvidence{StopReason: "end_turn"}, []string{usageUpdate, textChunk(thirdPartyQuota)}, "", "claude-opus-5-5", fixtureNow.Add(123*time.Hour + 22*time.Minute + 24*time.Second), QuotaGroupNonGoogle},
		{"in the log only", turnEvidence{StopReason: "refusal"}, nil, logPath, "gemini-4-neon", fixtureNow.Add(2*time.Hour + time.Second), QuotaGroupGemini},
		{"named nowhere", turnEvidence{StopReason: "refusal"}, nil, "", "gemini-4-neon", fixtureNow.Add(time.Hour), QuotaGroupGemini},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stop := tc.stop
			stop.LogPath = tc.logPath
			outcome, _ := transcript(t, stop, tc.model, tc.updates...)
			if outcome.Kind != KindQuota || !outcome.ResetsAt.Equal(tc.resets) || outcome.QuotaGroup != tc.group {
				t.Fatalf("outcome %+v, want resets %s group %s", outcome, tc.resets, tc.group)
			}
		})
	}
	// Negative control: a plain 429 without a quota reason is the service
	// being busy, retried after its own delay.
	outcome, _ := transcript(t, turnEvidence{StopReason: "end_turn"}, "gemini-4-neon", textChunk(rateLimited))
	if outcome.Kind != KindBusy || outcome.RetryDelay != 42*time.Second {
		t.Fatalf("rate limit: %+v", outcome)
	}
}

func TestStopsThatNeedTheAccountOrAFreshConversation(t *testing.T) {
	for _, stop := range []turnEvidence{
		{RPCError: &rpcError{Code: -32000, Message: "Authentication required"}},
		{StopReason: "end_turn", ErrorReport: "UNAUTHENTICATED (code 401): Request had invalid authentication credentials."},
	} {
		if outcome := classify(stop, fixtureNow); outcome.Kind != KindSignIn {
			t.Fatalf("%+v: %+v", stop, outcome)
		}
	}
	outcome, _ := transcript(t, turnEvidence{StopReason: "end_turn"}, "gemini-4-neon", textChunk(verification))
	if outcome.Kind != KindVerification || outcome.VerificationURL != "https://accounts.google.com/v3/signin/continue?plt=fixture" {
		t.Fatalf("verification: %+v", outcome)
	}
	foreign := `"validation_url":"https://accounts.google.com.example.invalid/continue"`
	if got := verificationURL(foreign); got != "" {
		t.Fatalf("foreign verification link accepted: %q", got)
	}
	outcome, _ = transcript(t, turnEvidence{StopReason: "end_turn"}, "claude-opus-5-5", textChunk(badSignature))
	if outcome.Kind != KindBrokenConversation {
		t.Fatalf("thinking signature: %+v", outcome)
	}
}

func TestBeforeWorkVerdict(t *testing.T) {
	// An error first: nothing happened, the prompt can start again elsewhere.
	for _, report := range []string{quotaResetsIn, thirdPartyQuota} {
		_, evidence := transcript(t, turnEvidence{StopReason: "end_turn"}, "gemini-4-neon", textChunk(report), usageUpdate)
		if !evidence.beforeWork() {
			t.Fatalf("error first: %+v", evidence)
		}
	}
	// A tool call, then the error: work began.
	_, evidence := transcript(t, turnEvidence{StopReason: "refusal"}, "gemini-4-neon", toolCall("Run tests"), textChunk(quotaResetsIn))
	if evidence.beforeWork() {
		t.Fatalf("tool call then error: %+v", evidence)
	}
	// The agent's own words, then the error: work began too.
	_, evidence = transcript(t, turnEvidence{StopReason: "refusal"}, "gemini-4-neon", textChunk("I'll start with the tests."), textChunk(quotaResetsIn))
	if evidence.beforeWork() {
		t.Fatalf("text then error: %+v", evidence)
	}
}

// The Opus quota stop of a real run on agy 1.5.21: its one agent message, an
// end_turn answer without usage, and these lines of its log, the startup
// errors every run logs included.
const (
	realQuotaChunk = "\n⚠ Third-party quota reached. Please switch to Gemini models or upgrade your subscription to increase your limits. Resets in 123h22m24s.\n"
	realQuotaLog   = `W1201 20:16:22.778791      83 cache.go:269] Cache(userInfo): Singleflight refresh failed: error getting token source: You are not logged into Antigravity.
E1201 20:16:22.780561     114 errorreport.go:282] error getting token source: You are not logged into Antigravity.
E1201 20:16:22.781116      13 errorreport.go:282] Failed to poll ListExperiments: error getting token source: You are not logged into Antigravity.
I1201 20:16:22.892054      68 server_oauth.go:221] applyAuthResult: email=someone@example.com, authMethod=consumer, quotaProject=
E1201 20:16:24.199808     416 errorreport.go:282] agent executor error: generating and executing: transport error (ResourceExhausted, HTTP 429): Third-party quota reached. Please switch to Gemini models or upgrade your subscription to increase your limits. Resets in 123h22m24s.: RESOURCE_EXHAUSTED (code 429): Third-party quota reached. Please switch to Gemini models or upgrade your subscription to increase your limits. Resets in 123h22m24s.
E1201 20:16:24.201025     416 errorreport.go:282] generating and executing: transport error (ResourceExhausted, HTTP 429): Third-party quota reached. Please switch to Gemini models or upgrade your subscription to increase your limits. Resets in 123h22m24s.: RESOURCE_EXHAUSTED (code 429): Third-party quota reached. Please switch to Gemini models or upgrade your subscription to increase your limits. Resets in 123h22m24s.
E1201 20:16:24.229429     144 file_watcher.go:194] skipping empty or temp file:
`
	// realStartLog is what a clean run logs: errors, none of them the turn's.
	realStartLog = `E1201 20:15:44.069217      72 errorreport.go:282] error getting token source: You are not logged into Antigravity.
I1201 20:15:44.582492      24 server_oauth.go:221] applyAuthResult: email=someone@example.com, authMethod=consumer, quotaProject=
`
)

func writeLog(t *testing.T, text string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "agy-acp-1.log")
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestTheRealQuotaStop(t *testing.T) {
	for _, tc := range []struct {
		name string
		stop turnEvidence
	}{
		{"as it ran", turnEvidence{StopReason: "end_turn", LogPath: writeLog(t, realQuotaLog)}},
		// Either agy's log or the missing usage is enough to read it as a stop.
		{"before agy flushed its log", turnEvidence{StopReason: "end_turn"}},
		{"with usage", turnEvidence{StopReason: "end_turn", Usage: true, LogPath: writeLog(t, realQuotaLog)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			outcome, evidence := transcript(t, tc.stop, "claude-opus-5-5", usageUpdate, textChunk(realQuotaChunk))
			want := fixtureNow.Add(123*time.Hour + 22*time.Minute + 24*time.Second)
			if outcome.Kind != KindQuota || !outcome.ResetsAt.Equal(want) || outcome.ResetFrom != ResetFromStop || outcome.QuotaGroup != QuotaGroupNonGoogle || !evidence.beforeWork() ||
				outcome.Message != "Third-party quota reached. Please switch to Gemini models or upgrade your subscription to increase your limits. Resets in 123h22m24s." {
				t.Fatalf("outcome %+v before work %v", outcome, evidence.beforeWork())
			}
		})
	}
	// A real success: usage, and a log with only its startup errors.
	if outcome, _ := transcript(t, turnEvidence{StopReason: "end_turn", Usage: true, LogPath: writeLog(t, realStartLog)}, "gemini-4-neon", textChunk("ok")); outcome.Kind != KindSuccess {
		t.Fatalf("clean run: %+v", outcome)
	}
}

// agy 1.5 words every failed turn "⚠ <message>", stripped of its status: each
// is a stop, read by its words.
func TestStopsInAgysOwnWords(t *testing.T) {
	for _, tc := range []struct {
		words string
		kind  Kind
	}{
		{"Your AI credits balance is too low to continue.", KindQuota},
		{"Quota exceeded for this model.", KindQuota},
		{"Individual model quota reached. Resets in 4m42s.", KindQuota},
		{"The model is overloaded. Please try again later.", KindBusy},
		{"Service unavailable", KindBusy},
		{"Model is currently at capacity", KindBusy},
		{"Resource has been exhausted (e.g. check quota).", KindBusy},
		{"Verify your account to continue.", KindVerification},
		{"Login required", KindSignIn},
		{"Authentication timed out", KindSignIn},
		{"messages.1.content.0.thinking.signature: Field required", KindBrokenConversation},
		{"Something nobody planned for.", KindFailed},
	} {
		outcome, _ := transcript(t, turnEvidence{StopReason: "end_turn"}, "gemini-4-neon", textChunk("\n⚠ "+tc.words+"\n"))
		if outcome.Kind != tc.kind {
			t.Fatalf("%q: %+v, want %s", tc.words, outcome, tc.kind)
		}
	}
}

// A report split across chunks after the agent's words, then a chunk of
// whitespace, is still the report; the words stay the agent's.
func TestASplitReportAfterWords(t *testing.T) {
	updates := []string{textChunk("Let me look at the tests.")}
	for _, piece := range []string{"\n", "⚠ The mo", "del is over", "loaded. Please try again later.", "\n", "  "} {
		updates = append(updates, textChunk(piece))
	}
	turn := &turn{ctx: context.Background()}
	turn.begin("s")
	for _, update := range updates {
		turn.update(json.RawMessage(update))
	}
	evidence := turn.evidence(turnEvidence{StopReason: "end_turn"})
	if outcome := classify(evidence, fixtureNow); outcome.Kind != KindBusy || outcome.Message != "The model is overloaded. Please try again later." {
		t.Fatalf("outcome %+v", outcome)
	}
	if words := strings.TrimSpace(turn.lastWords()); words != "Let me look at the tests." || evidence.beforeWork() {
		t.Fatalf("last words %q before work %v", words, evidence.beforeWork())
	}
}

// What an agent writes can read like a stop; with the usage of a finished
// turn and nothing in agy's log, it is the agent's reply, whole.
func TestRepliesThatOnlyLookLikeStops(t *testing.T) {
	logPath := writeLog(t, realStartLog)
	for _, updates := range [][]string{
		{toolCall("Read outcome.go"), textChunk("Quota reached is handled in outcome.go.")},
		{textChunk("Quota reached.")},
		{textChunk("The mapping is done. "), textChunk("Authentication required.")},
		{textChunk("Here is the line: "), textChunk("Error: INTERNAL (code 500): boom")},
		{textChunk("\n⚠ Quota reached.\n")},
	} {
		turn := &turn{ctx: context.Background()}
		turn.begin("s")
		for _, update := range updates {
			turn.update(json.RawMessage(update))
		}
		outcome := classify(turn.evidence(turnEvidence{StopReason: "end_turn", Usage: true, LogPath: logPath}), fixtureNow)
		if outcome.Kind != KindSuccess || !strings.Contains(turn.message(), "eached") && !strings.Contains(turn.message(), "required") && !strings.Contains(turn.message(), "boom") {
			t.Fatalf("%v: %+v message %q", updates, outcome, turn.message())
		}
	}
}

func TestStopsOnlyAgysLogOrStderrNames(t *testing.T) {
	// The agent's words, then a quota stop agy streamed nothing of.
	quota := writeLog(t, realStartLog+"E1201 errorreport.go:282] agent executor error: generating and executing: RESOURCE_EXHAUSTED (code 429): Individual quota reached. Resets in 2h0m1s.\n")
	outcome, evidence := transcript(t, turnEvidence{StopReason: "end_turn", LogPath: quota}, "gemini-4-neon", textChunk("I'll start with the tests."))
	if outcome.Kind != KindQuota || !outcome.ResetsAt.Equal(fixtureNow.Add(2*time.Hour+time.Second)) || outcome.ResetFrom != ResetFromDiagnostics || evidence.beforeWork() ||
		outcome.Message != "RESOURCE_EXHAUSTED (code 429): Individual quota reached. Resets in 2h0m1s." {
		t.Fatalf("log-only quota: %+v", outcome)
	}
	// A turn that said nothing: stderr says why.
	for stderr, kind := range map[string]Kind{"Authentication required": KindSignIn, "UNAVAILABLE (code 503): busy": KindBusy, "panic: nil map": KindFailed} {
		if outcome := classify(turnEvidence{StopReason: "end_turn", Usage: true, Stderr: stderr}, fixtureNow); outcome.Kind != kind {
			t.Fatalf("%q: %+v", stderr, outcome)
		}
	}
}

func TestVerificationLinkStaysPrivate(t *testing.T) {
	logPath := writeLog(t, `E1201 agent executor error: PERMISSION_DENIED (code 403): Verify your account to continue. {"error":{"details":[{"metadata":{"validation_url":"https://accounts.google.com/v3/signin/continue?plt=CHALLENGE&flowName=x"},"reason":"VALIDATION_REQUIRED"}]}}`+"\n")
	outcome, _ := transcript(t, turnEvidence{StopReason: "end_turn", LogPath: logPath}, "gemini-4-neon", textChunk("\n⚠ Verify your account to continue.\n"))
	if outcome.Kind != KindVerification || outcome.VerificationURL != "https://accounts.google.com/v3/signin/continue?plt=CHALLENGE&flowName=x" || strings.Contains(outcome.Message, "CHALLENGE") {
		t.Fatalf("verification: %+v", outcome)
	}
	for _, foreign := range []string{
		`"validation_url":"https://user@accounts.google.com/continue"`,
		`"validation_url":"https://accounts.google.com.example.invalid/continue"`,
	} {
		if got := verificationURL(foreign); got != "" {
			t.Fatalf("%s accepted: %q", foreign, got)
		}
	}
	if got := verificationURL("map[validation_url:https://accounts.google.com/v3/signin/continue?plt=x]"); got != "https://accounts.google.com/v3/signin/continue?plt=x" {
		t.Fatalf("map form: %q", got)
	}
}

func TestTheNewestResetInTheLogStands(t *testing.T) {
	logPath := writeLog(t, "W1201 retrying: RESOURCE_EXHAUSTED retryDelay:5s]\nE1201 quota: Individual quota reached. Resets in 3h0m0s.\n")
	outcome, _ := transcript(t, turnEvidence{StopReason: "refusal", LogPath: logPath}, "gemini-4-neon")
	if outcome.Kind != KindQuota || !outcome.ResetsAt.Equal(fixtureNow.Add(3*time.Hour)) || outcome.ResetFrom != ResetFromDiagnostics {
		t.Fatalf("outcome %+v", outcome)
	}
	if _, ok := resetAt("Resets in 2min", fixtureNow); ok {
		t.Fatal(`"Resets in 2min" read as two minutes`)
	}
}

func TestSafeTextKeepsAccountsOut(t *testing.T) {
	raw := "applyAuthResult: email=someone.else@example.com; Authorization: Bearer ya29.a0AfH6SMBxyz0123456789abcdef; see https://user:pw@accounts.google.com/signin?plt=CHALLENGE#frag; refresh_token=1//0gABCDEFGHIJKLMNOPQRSTUV"
	safe := safeText(raw)
	for _, secret := range []string{"someone.else@example.com", "ya29.", "user:pw", "CHALLENGE", "frag", "1//0g"} {
		if strings.Contains(safe, secret) {
			t.Fatalf("%q kept in %q", secret, safe)
		}
	}
	if !strings.Contains(safe, "https://accounts.google.com/signin") {
		t.Fatalf("the link's place went too: %q", safe)
	}
}

// A file edit's tool call ends the text before it and is work.
func TestAToolCallWithContentIsWork(t *testing.T) {
	turn := &turn{ctx: context.Background()}
	turn.begin("s")
	for _, update := range []string{textChunk("Editing."), toolCall("main.go"), textChunk("Done.")} {
		turn.update(json.RawMessage(update))
	}
	evidence := turn.evidence(turnEvidence{StopReason: "end_turn", Usage: true})
	if evidence.ToolCalls != 1 || turn.message() != "Done." || classify(evidence, fixtureNow).Kind != KindSuccess {
		t.Fatalf("tools %d message %q", evidence.ToolCalls, turn.message())
	}
	// Edits and no words: a finished turn all the same.
	edits := newTurn(toolCall("main.go"))
	if outcome := classify(edits.evidence(turnEvidence{StopReason: "end_turn", Usage: true}), fixtureNow); outcome.Kind != KindSuccess {
		t.Fatalf("edit-only turn: %+v", outcome)
	}
}
