package codex

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/nklisch/peeragent/internal/accountpool"
)

type stubPool struct {
	accounts []accountpool.AccountTarget
	recorded []struct {
		account string
		outcome accountpool.Outcome
	}
}

func (s *stubPool) Next(_ context.Context, ask accountpool.Ask) (accountpool.AccountTarget, *accountpool.Refusal, error) {
	tried := map[string]bool{}
	for _, name := range ask.Tried {
		tried[name] = true
	}
	for _, acc := range s.accounts {
		if !tried[acc.Name] {
			return acc, nil, nil
		}
	}
	return accountpool.AccountTarget{}, &accountpool.Refusal{
		Kind:     accountpool.KindQuota,
		Message:  "every account in the pool is spent",
		ResetsAt: time.Now().UTC().Add(time.Hour),
		Scope:    accountpool.ScopePool,
	}, nil
}

func (s *stubPool) Record(_ context.Context, account, _ string, outcome accountpool.Outcome) error {
	s.recorded = append(s.recorded, struct {
		account string
		outcome accountpool.Outcome
	}{account, outcome})
	return nil
}

func TestExecAccountsHandsOnAfterUsageLimit(t *testing.T) {
	pool := &stubPool{
		accounts: []accountpool.AccountTarget{
			{Name: "alpha", Dir: "/tmp/codex-alpha"},
			{Name: "beta", Dir: "/tmp/codex-beta"},
		},
	}
	var seenHomes []string
	var seenPrompts []string
	call := 0
	res, err := execAccountsWith(context.Background(), Options{
		CWD:    t.TempDir(),
		Model:  "gpt-6-luna",
		Prompt: "Fix the bug",
	}, accountpool.PoolOptions{
		Handoff: accountpool.Handoff{JobID: "job-123", StartRevision: "abc123"},
	}, pool, func(_ context.Context, opts Options) (Result, error) {
		call++
		for _, kv := range opts.Env {
			if v, ok := strings.CutPrefix(kv, "CODEX_HOME="); ok {
				seenHomes = append(seenHomes, v)
			}
		}
		seenPrompts = append(seenPrompts, opts.Prompt)
		if call == 1 {
			return Result{
				ExitCode:       1,
				UsageLimited:   true,
				FailureMessage: "You've hit your usage limit. Try again in 2 hours 15 minutes.",
				AgentSession:   "sess-a",
				RawStdout:      `{"type":"item.completed","item":{"type":"command_execution"}}`,
				FinalMessage:   "Inspected parser.go before hitting limit.",
			}, nil
		}
		return Result{
			ExitCode:     0,
			Stdout:       "Fixed the bug.",
			FinalMessage: "Fixed the bug.",
			AgentSession: "sess-b",
		}, nil
	})
	if err != nil {
		t.Fatalf("ExecAccounts: %v", err)
	}
	if res.ExitCode != 0 || res.FinalMessage != "Fixed the bug." {
		t.Fatalf("unexpected result: %+v", res)
	}
	// Job metadata names the account by its pool name only.
	if res.Account != "beta" || res.SessionAccount != "beta" || res.AgentSession != "sess-b" {
		t.Fatalf("metadata account/session: %+v", res)
	}
	if len(res.Attempts) != 2 || res.Attempts[0].Account != "alpha" || res.Attempts[0].Outcome != "quota" || res.Attempts[1].Account != "beta" || res.Attempts[1].Outcome != "success" {
		t.Fatalf("attempts: %+v", res.Attempts)
	}
	if len(seenHomes) != 2 || seenHomes[0] != "/tmp/codex-alpha" || seenHomes[1] != "/tmp/codex-beta" {
		t.Fatalf("CODEX_HOME per attempt = %v", seenHomes)
	}
	if !strings.Contains(seenPrompts[1], "Note from peeragent") || !strings.Contains(seenPrompts[1], "abc123") || !strings.Contains(seenPrompts[1], "Inspected parser.go") {
		t.Fatalf("second attempt missing continuation context: %q", seenPrompts[1])
	}
}

func TestParseUsageReset(t *testing.T) {
	now := time.Date(2026, 11, 3, 18, 0, 0, 0, time.UTC)
	if at, ok := ParseUsageReset("You've hit your usage limit. Visit https://chatgpt.com/settings/usage to purchase more credits or try again at Nov 3rd, 2026 11:48 PM.", now); !ok || at.Hour() != 23 || at.Minute() != 48 {
		t.Fatalf("date parse: at=%v ok=%v", at, ok)
	}
	if at, ok := ParseUsageReset("You've hit your usage limit. Try again in 2 hours 15 minutes.", now); !ok || !at.Equal(now.Add(2*time.Hour+15*time.Minute)) {
		t.Fatalf("duration parse: at=%v ok=%v", at, ok)
	}
	if _, ok := ParseUsageReset("You've hit your usage limit.", now); ok {
		t.Fatal("expected false when no time present")
	}
}

func TestAnyActionCountsAsWork(t *testing.T) {
	for line, want := range map[string]bool{
		`{"type":"item.started","item":{"type":"command_execution"}}`:        true,
		`{"type":"item.completed","item":{"type":"an_action_of_next_year"}}`: true,
		`{"type":"turn.completed"}`:                                          true,
		`{"type":"thread.started"}` + "\n" + `{"type":"turn.started"}`:       false,
		`{"type":"item.completed","item":{"type":"reasoning"}}`:              false,
		`{"type":"error","message":"stream error"}` + "\n" + `not json`:      false,
	} {
		if got := didWork(Result{RawStdout: line}); got != want {
			t.Errorf("%s: %v", line, got)
		}
	}
}
