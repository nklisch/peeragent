package main

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/nklisch/peeragent/internal/accountpool"
	"github.com/nklisch/peeragent/internal/claudepool"
	"github.com/nklisch/peeragent/internal/input"
)

func TestClaudePoolStatus(t *testing.T) {
	t.Setenv("PEERAGENT_CLAUDE_POOL_DIR", t.TempDir())
	s, err := claudepool.Open()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if err = s.Update(now, func(c *accountpool.Config, _ *accountpool.State) ([]accountpool.Event, error) {
		c.Accounts = []accountpool.Account{{Name: "blue", Enabled: true, Automatic: true}}
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}
	if err = s.KeepReadings("blue", accountpool.Readings{Groups: map[string]accountpool.GroupQuota{"claude": {Windows: []accountpool.Window{{ID: "weekly", Window: "weekly", Fraction: .56, ResetAt: now.Add(time.Hour)}}}}}, "probe", now); err != nil {
		t.Fatal(err)
	}
	for _, flag := range []string{"--json", "--text"} {
		req, err := input.Parse([]string{"claude-pool", "status", flag}, nil, nil)
		if err != nil || req.Pool.Provider != "claude" {
			t.Fatalf("parse: %v", err)
		}
		var b bytes.Buffer
		if err := claudeStatus(&b, s, req.Pool.JSON); err != nil {
			t.Fatal(err)
		}
		want := "weekly 56% left"
		if flag == "--json" {
			want = `"fraction":0.56`
		}
		if !strings.Contains(b.String(), want) {
			t.Fatal(b.String())
		}
	}
}

func TestClaudeGatewayCommands(t *testing.T) {
	for _, cmd := range []string{"serve", "import", "check", "rollback", "install-service"} {
		r, err := input.Parse([]string{"claude-pool", cmd}, nil, nil)
		if err != nil || r.Pool.Command != cmd || r.Pool.Provider != "claude" {
			t.Fatalf("%s: %v", cmd, err)
		}
		if _, err := input.Parse([]string{"claude-pool", cmd, "--port", "8080"}, nil, nil); err == nil {
			t.Fatal("accepted alternate cutover port")
		}
	}
}
