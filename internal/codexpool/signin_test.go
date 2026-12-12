package codexpool

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/nklisch/peeragent/internal/testsupport/fakecodex"
)

// A device sign-in reads the address and code from Codex's colored output as
// plain text, and writes that output without terminal escapes.
func TestLoginReadsDevicePromptAsPlainText(t *testing.T) {
	fakecodex.Install(t)
	var out bytes.Buffer
	var prompts []SignInPrompt
	err := Login(context.Background(), LoginOptions{
		CodexHome:  t.TempDir(),
		DeviceAuth: true,
		Output:     &out,
		OnPrompt:   func(p SignInPrompt) { prompts = append(prompts, p) },
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(prompts) == 0 {
		t.Fatal("no sign-in prompt read")
	}
	want := SignInPrompt{Device: true, Link: fakecodex.DeviceLink, UserCode: fakecodex.UserCode}
	if got := prompts[len(prompts)-1]; got != want || !got.Ready() {
		t.Fatalf("prompt = %+v, want %+v", got, want)
	}
	text := out.String()
	if strings.ContainsRune(text, 0x1b) {
		t.Fatalf("output kept terminal escapes: %q", text)
	}
	for _, line := range []string{"   " + fakecodex.DeviceLink, "   " + fakecodex.UserCode, "2. Enter this one-time code (expires in 15 minutes)"} {
		if !strings.Contains(text, line+"\n") {
			t.Fatalf("output lacks the line %q:\n%s", line, text)
		}
	}
}

// An interactive terminal gets Codex's own bytes, colors included.
func TestLoginPassesOutputThroughForATerminal(t *testing.T) {
	fakecodex.Install(t)
	var out bytes.Buffer
	if err := Login(context.Background(), LoginOptions{CodexHome: t.TempDir(), DeviceAuth: true, Output: &out, Passthrough: true}); err != nil {
		t.Fatal(err)
	}
	if out.String() != fakecodex.DeviceOutput {
		t.Fatalf("passthrough output = %q", out.String())
	}
}

// The browser sign-in's address is read from Codex's stderr.
func TestLoginReadsBrowserPrompt(t *testing.T) {
	_, record := fakecodex.Install(t)
	var got SignInPrompt
	if err := Login(context.Background(), LoginOptions{CodexHome: t.TempDir(), KeepBrowserClosed: true, OnPrompt: func(p SignInPrompt) { got = p }}); err != nil {
		t.Fatal(err)
	}
	if want := (SignInPrompt{Link: fakecodex.BrowserLink}); got != want || !got.Ready() {
		t.Fatalf("prompt = %+v, want %+v", got, want)
	}
	if calls := readCalls(t, record); strings.Join(calls[0].Args, " ") != "login" {
		t.Fatalf("args = %v, want [login]", calls[0].Args)
	}
}

// A failed sign-in says what Codex said, as plain text and without the code.
func TestLoginFailureSaysWhyInPlainText(t *testing.T) {
	fakecodex.Install(t)
	t.Setenv(fakecodex.FailEnv, "Error logging in with device code: device code expired")
	err := Login(context.Background(), LoginOptions{CodexHome: t.TempDir(), DeviceAuth: true})
	if err == nil {
		t.Fatal("Login succeeded")
	}
	msg := err.Error()
	if !strings.Contains(msg, "Error logging in with device code: device code expired") || strings.ContainsRune(msg, 0x1b) || strings.Contains(msg, fakecodex.UserCode) {
		t.Fatalf("error = %q", msg)
	}
}
