package agypool

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/nklisch/peeragent/internal/gemini"
)

// A test reads the account's quota from the agy it runs, records it and
// stamps the probe bound; a test agy that opened no session reads nothing.
func TestATestReadsTheQuotaSummary(t *testing.T) {
	if !QuotaReadable() {
		t.Skip("quota is read on Linux only")
	}
	now := time.Now()
	fakeServer(t, true, func() string { return fakeSummary(0.85, 0.83, now.Add(6*24*time.Hour), now.Add(3*time.Hour)) })
	for _, tc := range []struct {
		name    string
		outcome gemini.Outcome
		read    bool
	}{
		{"signed in", gemini.Outcome{Kind: gemini.KindSuccess, Message: "signed in"}, true},
		{"control: no session", gemini.Outcome{Kind: gemini.KindSignIn, Message: "Authentication required"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := poolWith(t)
			seam(t, &probeAgy, func(ctx context.Context, _ string, during func(context.Context, int)) gemini.Outcome {
				if tc.outcome.Kind == gemini.KindSuccess && during != nil {
					during(ctx, os.Getpid())
				}
				return tc.outcome
			})
			if _, err := store.Test(context.Background(), "a"); err != nil {
				t.Fatal(err)
			}
			_, st, _ := store.Load()
			q := st.Accounts["a"].Groups[gemini.QuotaGroupGemini].Quota
			if (q != nil) != tc.read || tc.read && (len(q.Windows) != 2 || q.Windows[0].Fraction != 0.85 || st.Accounts["a"].QuotaProbedAt.IsZero()) {
				t.Fatalf("reading %+v, probed at %v", q, st.Accounts["a"].QuotaProbedAt)
			}
			line := store.TestedLine("a")
			if tc.read && !strings.Contains(line, "Gemini: weekly 85%, 5-hour 83%.") || !tc.read && strings.Contains(line, "Gemini:") {
				t.Fatalf("line %q", line)
			}
		})
	}
}

// A test of a spent account says when it is back: Claude/GPT's 5-hour limit
// reads empty (the fake leaves its fraction out).
func TestATestOfASpentAccountShowsTheHold(t *testing.T) {
	if !QuotaReadable() {
		t.Skip("quota is read on Linux only")
	}
	now := time.Now()
	five := now.Add(90 * time.Minute)
	fakeServer(t, true, func() string { return fakeSummary(0.85, 0.83, now.Add(6*24*time.Hour), five) })
	store := poolWith(t)
	seam(t, &probeAgy, func(ctx context.Context, _ string, during func(context.Context, int)) gemini.Outcome {
		during(ctx, os.Getpid())
		return gemini.Outcome{Kind: gemini.KindSuccess}
	})
	if _, err := store.Test(context.Background(), "a"); err != nil {
		t.Fatal(err)
	}
	line := store.TestedLine("a")
	if !strings.Contains(line, "Claude/GPT: weekly 30%, 5-hour 0% (back "+clock(five.UTC(), now)+").") {
		t.Fatalf("line %q", line)
	}
	// Control: the group with room names no time.
	if strings.Contains(line, "83% (back") {
		t.Fatalf("Gemini is not held: %q", line)
	}
}

// A full limit says it has not started in place of its sliding reset; a
// used one keeps saying nothing of the kind.
func TestAFullLimitSaysItHasNotStarted(t *testing.T) {
	if !QuotaReadable() {
		t.Skip("quota is read on Linux only")
	}
	now := time.Now()
	st := readAs(State{}, "a", limits(1, now.Add(7*24*time.Hour), 0.4, now.Add(2*time.Hour)), now)
	line := QuotaLine(st, "a", now.Add(time.Minute))
	if !strings.Contains(line, "weekly 100% (not started: begins at first use)") {
		t.Fatalf("full weekly: %q", line)
	}
	if strings.Contains(line, "5-hour 40% (not started") {
		t.Fatalf("control: the used 5-hour limit: %q", line)
	}
}
