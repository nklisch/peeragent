//go:build linux || darwin

package gemini

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/nklisch/peeragent/internal/testsupport/fakeagy"
)

// login signs a fresh folder in with the fake agy, the code read from code.
func login(t *testing.T, script fakeagy.Script, code io.Reader, wait time.Duration) (string, error, string, []fakeagy.Entry, time.Duration) {
	t.Helper()
	dir, record := fakeAgy(t, script)
	account := filepath.Join(dir, "account")
	if err := os.MkdirAll(filepath.Join(account, AppDataDir), 0o700); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	began := time.Now()
	email, err := Login(context.Background(), LoginOptions{GeminiDir: account, Code: code, Output: &out, CodeWait: wait})
	return email, err, out.String(), fakeagy.Read(t, record), time.Since(began)
}

// gone fails the test if the fake's process is still running.
func gone(t *testing.T, entries []fakeagy.Entry) {
	t.Helper()
	if len(entries) == 0 || entries[0].PID == 0 {
		t.Fatalf("no start recorded: %+v", entries)
	}
	if err := syscall.Kill(entries[0].PID, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("agy %d is still running after the sign-in returned (%v)", entries[0].PID, err)
	}
}

func TestLoginTakesTheCodeOrTheAddressGoogleLandsOn(t *testing.T) {
	for _, pasted := range []string{
		"4/right-code\n",
		"  4/right-code \r\n",
		"https://antigravity.google/oauth-callback?state=s&code=4/right-code&scope=email\n",
	} {
		_, err, out, entries, _ := login(t, fakeagy.Script{LoginCode: "4/right-code"}, strings.NewReader(pasted), 0)
		if err != nil {
			t.Fatalf("%q: %v", pasted, err)
		}
		if !strings.Contains(out, "Got the code; signing in") || strings.Contains(out, "right-code") || strings.Contains(out, fakeagy.LoginSentinel) {
			t.Fatalf("%q: output %q", pasted, out)
		}
		gone(t, entries)
	}
}

func TestLoginEndsWhenGoogleRefusesTheCode(t *testing.T) {
	// The fake, like agy, keeps running after it reports the refusal.
	_, err, out, entries, took := login(t, fakeagy.Script{LoginCode: "4/right-code"}, strings.NewReader("4/stale\n"), 0)
	if !errors.Is(err, ErrCodeRefused) || took > 20*time.Second {
		t.Fatalf("err %v after %s", err, took)
	}
	if strings.Contains(out, "stale") || strings.Contains(err.Error(), "stale") {
		t.Fatalf("the code showed: %q %v", out, err)
	}
	gone(t, entries)
}

func TestLoginStopsWhenNoCodeComes(t *testing.T) {
	never, _ := io.Pipe()
	_, err, _, entries, took := login(t, fakeagy.Script{LoginCode: "4/right-code"}, never, 300*time.Millisecond)
	if !errors.Is(err, ErrNoCode) || took > 20*time.Second {
		t.Fatalf("err %v after %s", err, took)
	}
	gone(t, entries)

	// Control: input that ends without a code stops it too.
	_, err, _, entries, _ = login(t, fakeagy.Script{LoginCode: "4/right-code"}, strings.NewReader("\n  \n"), 0)
	if !errors.Is(err, ErrNoCode) {
		t.Fatalf("ended input: %v", err)
	}
	gone(t, entries)
}
