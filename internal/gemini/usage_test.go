package gemini

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/nklisch/peeragent/internal/testsupport/fakeagy"
)

const usageText = "### Quota\n- **Gemini Models**\n  - Weekly Limit Remaining: 64% (resets 2026-12-26 03:02 UTC)\n"

// A job's usage is read on a session of its own on the job's agy: the read
// answers while the job's turn still runs, and its text stays out of the
// job's reply. The read as the attempt ends asks once more.
func TestAJobsUsageIsReadBesideItsTurn(t *testing.T) {
	dir, record := fakeAgy(t, fakeagy.Script{SessionID: "job", Version: "1.6.1", Reply: "Job done.", PromptDelayMS: 1500, Usage: usageText})
	type read struct {
		usage Usage
		err   error
		at    time.Time
	}
	during := make(chan read, 1)
	var final read
	opts := Options{Watch: func(r ReadUsage) func(bool) {
		go func() {
			time.Sleep(300 * time.Millisecond)
			u, err := r(context.Background())
			during <- read{u, err, time.Now()}
		}()
		return func(bool) {
			u, err := r(context.Background())
			final = read{u, err, time.Now()}
		}
	}}
	attempt, _, err, _ := attemptIn(t, context.Background(), dir, opts)
	ended := time.Now()
	if err != nil || attempt.Outcome.Kind != KindSuccess || attempt.Message != "Job done." {
		t.Fatalf("attempt %+v %v", attempt, err)
	}
	got := <-during
	if got.err != nil || got.usage.Text != usageText || got.usage.Version != "1.6.1" {
		t.Fatalf("read during the turn: %+v", got)
	}
	if final.err != nil || final.usage.Text != usageText {
		t.Fatalf("read as the attempt ended: %+v", final)
	}
	// The turn held its prompt 1.5 s; the read did not wait for it.
	if !got.at.Before(ended.Add(-time.Second)) {
		t.Fatalf("the read waited for the turn: read %v, ended %v", got.at, ended)
	}
	var usageSessions []string
	news := 0
	for _, entry := range fakeagy.Read(t, record) {
		switch entry.Method {
		case "session/new":
			news++
		case "session/prompt":
			var params struct {
				SessionID string `json:"sessionId"`
				Prompt    []struct{ Text string }
			}
			_ = json.Unmarshal(entry.Params, &params)
			if params.Prompt[0].Text == UsageCommand {
				usageSessions = append(usageSessions, params.SessionID)
			}
		}
	}
	if news != 2 || len(usageSessions) != 2 || usageSessions[0] == "job" || usageSessions[0] != usageSessions[1] {
		t.Fatalf("sessions opened %d, usage read on %q", news, usageSessions)
	}
}

// A probe reads usage on its own session, where no turn runs; a read agy
// refuses for a while says how long.
func TestAProbeReadsUsageOnItsSession(t *testing.T) {
	for _, tc := range []struct {
		name   string
		script fakeagy.Script
		wait   bool
	}{
		{"answered", fakeagy.Script{SessionID: "probe", Usage: usageText}, false},
		{"asked to wait", fakeagy.Script{SessionID: "probe", UsageError: &fakeagy.RPCError{Code: 429, Message: "UNAVAILABLE (code 503): The service is overloaded. retryDelay:90s]"}}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, record := fakeAgy(t, tc.script)
			var usage Usage
			var readErr error
			outcome := ProbeWith(context.Background(), dir, func(ctx context.Context, read ReadUsage) {
				usage, readErr = read(ctx)
			})
			if outcome.Kind != KindSuccess {
				t.Fatalf("probe %+v", outcome)
			}
			var wait *UsageWaitError
			if tc.wait {
				if !errors.As(readErr, &wait) || wait.Delay != 90*time.Second {
					t.Fatalf("read %v", readErr)
				}
				return
			}
			if readErr != nil || usage.Text != usageText {
				t.Fatalf("read %+v %v", usage, readErr)
			}
			if got := strings.Join(methodsSent(t, record), " "); got != "initialize session/new session/prompt" {
				t.Fatalf("sent %s", got)
			}
		})
	}
}
