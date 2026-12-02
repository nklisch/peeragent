package gemini

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

var fixtureNow = time.Date(2026, 11, 21, 4, 25, 0, 0, time.UTC)

func textChunk(text string) string {
	data, _ := json.Marshal(map[string]any{"sessionId": "s", "update": map[string]any{
		"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": text}}})
	return string(data)
}

func toolCall(title string) string {
	data, _ := json.Marshal(map[string]any{"sessionId": "s", "update": map[string]any{
		"sessionUpdate": "tool_call", "toolCallId": "call-" + title, "title": title, "kind": "execute", "status": "in_progress"}})
	return string(data)
}

const usageUpdate = `{"sessionId":"s","update":{"sessionUpdate":"usage_update","used":9000,"size":1048576}}`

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
