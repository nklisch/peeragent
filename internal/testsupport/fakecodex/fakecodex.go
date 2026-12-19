// Package fakecodex is a stand-in for the codex CLI: a copy of a test binary
// named codex answers `login` (printing sign-in prompts in Codex's own shape,
// terminal colors included, with a made-up code), `login status` and
// `codex app-server` account and usage reads, and records its calls.
package fakecodex

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// The sign-in prompts `codex login` prints, in the shape codex-cli 0.177
// prints them (colors included even into a pipe). The code is made up.
const (
	UserCode   = "QZ7K-M4P2X"
	DeviceLink = "https://auth.openai.com/codex/device"
	// BrowserLink stands in for the browser flow's authorize address.
	BrowserLink = "https://auth.openai.com/oauth/authorize?response_type=code&client_id=app_FAKE&redirect_uri=http%3A%2F%2Flocalhost%3A1455%2Fauth%2Fcallback&state=FAKE-STATE"

	DeviceOutput = "\nWelcome to Codex [v\x1b[90m0.177.1\x1b[0m]\n" +
		"\x1b[90mOpenAI's command-line coding agent\x1b[0m\n\n" +
		"Follow these steps to sign in with ChatGPT using device code authorization:\n\n" +
		"1. Open this link in your browser and sign in to your account\n" +
		"   \x1b[94m" + DeviceLink + "\x1b[0m\n\n" +
		"2. Enter this one-time code \x1b[90m(expires in 15 minutes)\x1b[0m\n" +
		"   \x1b[94m" + UserCode + "\x1b[0m\n\n" +
		"\x1b[90mContinue only if you started this login in Codex. If a website or another person gave you this code, cancel.\x1b[0m\n\n"
	BrowserOutput = "Starting local login server on http://localhost:1455.\n" +
		"If your browser did not open, navigate to this URL to authenticate:\n\n" +
		BrowserLink + "\n\n" +
		"On a remote or headless machine? Use `codex login --device-auth` instead.\n"

	// GateEnv names a file `login` waits for, after printing its prompt and
	// before it signs in, so a test can see the sign-in in flight.
	GateEnv = "FAKE_CODEX_LOGIN_GATE"
	// FailEnv makes `login` print this line to stderr and fail.
	FailEnv = "FAKE_CODEX_LOGIN_FAIL"
)

// IsCodex says the running binary is the stand-in codex.
func IsCodex() bool {
	return strings.TrimSuffix(filepath.Base(os.Args[0]), ".exe") == "codex"
}

// login prints the sign-in prompt and waits for the gate, if any.
func login(device bool) {
	if device {
		_, _ = os.Stdout.WriteString(DeviceOutput)
	} else {
		_, _ = os.Stderr.WriteString(BrowserOutput)
	}
	if gate := os.Getenv(GateEnv); gate != "" {
		for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
			if _, err := os.Stat(gate); err == nil {
				break
			}
		}
	}
	if line := os.Getenv(FailEnv); line != "" {
		_, _ = os.Stderr.WriteString("\x1b[31m" + line + "\x1b[0m\n")
		os.Exit(1)
	}
}

// Main is a stand-in `codex` binary that records its arguments and
// CODEX_HOME, handles `login`, `login status`, and `app-server --listen stdio://`
// (account/read, account/rateLimits/read, account/rateLimitResetCredit/consume).
func Main() {
	recordPath := os.Getenv("FAKE_CODEX_RECORD")
	if recordPath != "" {
		rec := map[string]any{
			"args":       os.Args[1:],
			"codex_home": os.Getenv("CODEX_HOME"),
		}
		line, _ := json.Marshal(rec)
		f, err := os.OpenFile(recordPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err == nil {
			_, _ = f.Write(append(line, '\n'))
			_ = f.Close()
		}
	}
	if len(os.Args) < 2 {
		os.Exit(2)
	}
	switch os.Args[1] {
	case "login":
		if len(os.Args) >= 3 && os.Args[2] == "status" {
			if _, err := os.Stat(filepath.Join(os.Getenv("CODEX_HOME"), "auth.json")); err == nil {
				_, _ = os.Stdout.WriteString("Logged in using ChatGPT\n")
				os.Exit(0)
			}
			_, _ = os.Stdout.WriteString("Not logged in\n")
			os.Exit(1)
		}
		login(slices.Contains(os.Args[2:], "--device-auth"))
		// Simulate `codex login` writing auth.json inside CODEX_HOME.
		home := os.Getenv("CODEX_HOME")
		if home != "" {
			_ = os.MkdirAll(home, 0o700)
			_ = os.WriteFile(filepath.Join(home, "auth.json"), []byte(`{"fake":"ok"}`+"\n"), 0o600)
		}
		os.Exit(0)
	case "app-server":
		appServer()
	default:
		os.Exit(0)
	}
}

func appServer() {
	home := os.Getenv("CODEX_HOME")
	email := os.Getenv("FAKE_CODEX_EMAIL")
	if email == "" {
		email = filepath.Base(home) + "@example.com"
	}
	used5h := 20.0
	used7d := 17.0
	exists := func(file string) bool { _, err := os.Stat(filepath.Join(home, file)); return err == nil }
	if exists("fake-spent") {
		used7d = 100
	}
	resets := 2
	consumed := ""
	if data, err := os.ReadFile(filepath.Join(home, "fake-reset-consumed")); err == nil && len(data) > 0 {
		consumed = string(data)
		used5h = 0
		used7d = 0
		resets = 1
	}
	reset5h := time.Now().UTC().Add(3 * time.Hour).Unix()
	reset7d := time.Now().UTC().Add(5 * 24 * time.Hour).Unix()
	if consumed != "" {
		reset7d = time.Now().UTC().Add(7 * 24 * time.Hour).Unix()
	}
	exp := time.Now().UTC().Add(48 * time.Hour).Unix()

	dec := json.NewDecoder(os.Stdin)
	enc := json.NewEncoder(os.Stdout)
	for {
		var req struct {
			ID     *int           `json:"id"`
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		if err := dec.Decode(&req); err != nil {
			os.Exit(0)
		}
		if req.ID == nil {
			continue
		}
		switch req.Method {
		case "initialize":
			_ = enc.Encode(map[string]any{"id": *req.ID, "result": map[string]any{"codexHome": home}})
		case "account/read":
			if req.Params["refreshToken"] == true {
				_ = os.WriteFile(filepath.Join(home, "fake-renewed"), []byte("yes"), 0600)
			}
			_ = enc.Encode(map[string]any{
				"id": *req.ID,
				"result": map[string]any{
					"account": map[string]any{
						"type":     "chatgpt",
						"email":    email,
						"planType": "pro",
					},
					"requiresOpenaiAuth": true,
				},
			})
		case "account/rateLimits/read":
			if exists("fake-gate") {
				_ = os.WriteFile(filepath.Join(home, "fake-gate-entered"), []byte("1"), 0o600)
				for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
					if !exists("fake-gate") {
						break
					}
				}
			}
			if raw, err := os.ReadFile(filepath.Join(home, "fake-rate-limit")); err == nil && len(raw) > 0 {
				var rl struct {
					Code    int    `json:"code"`
					Message string `json:"message"`
				}
				if json.Unmarshal(raw, &rl) != nil || rl.Message == "" {
					rl.Code = 429
					rl.Message = strings.TrimSpace(string(raw))
				}
				_ = enc.Encode(map[string]any{"id": *req.ID, "error": map[string]any{"code": rl.Code, "message": rl.Message}})
				continue
			}
			if exists("fake-unauthorized") && !exists("fake-renewed") || exists("fake-revoked") {
				_ = enc.Encode(map[string]any{"id": *req.ID, "error": map[string]any{"code": -1, "message": "401 Unauthorized"}})
				continue
			}
			if exists("fake-failed") {
				_ = enc.Encode(map[string]any{"id": *req.ID, "error": map[string]any{"code": -1, "message": "temporarily unavailable"}})
				continue
			}
			var credits []map[string]any
			for i, id := range []string{"rc_1", "rc_2"} {
				if id != consumed {
					credits = append(credits, map[string]any{"id": id, "resetType": "codexRateLimits", "status": "available", "grantedAt": time.Now().Add(-24 * time.Hour).Unix(), "expiresAt": exp - int64(i)*3600, "title": "Full reset", "description": "Free reset credit"})
				}
			}
			_ = enc.Encode(map[string]any{
				"id": *req.ID,
				"result": map[string]any{
					"ordinaryUsageAllowed": true,
					"rateLimits": map[string]any{
						"limitId": "codex",
						"primary": map[string]any{
							"usedPercent":        used5h,
							"windowDurationMins": 300,
							"resetsAt":           reset5h,
						},
						"secondary": map[string]any{
							"usedPercent":        used7d,
							"windowDurationMins": 10080,
							"resetsAt":           reset7d,
						},
						"credits": map[string]any{
							"hasCredits": true,
							"unlimited":  false,
							"balance":    "120.5000",
						},
						"planType": "pro",
					},
					"rateLimitResetCredits": map[string]any{
						"availableCount": resets,
						"credits":        credits,
					},
				},
			})
		case "account/rateLimitResetCredit/consume":
			if exists("fake-reset-failed") {
				_ = enc.Encode(map[string]any{"id": *req.ID, "error": map[string]any{"code": -1, "message": "temporarily unavailable"}})
				continue
			}
			if outcome := os.Getenv("FAKE_CODEX_RESET_OUTCOME"); outcome != "" {
				_ = enc.Encode(map[string]any{"id": *req.ID, "result": map[string]any{"outcome": outcome}})
				continue
			}
			id, _ := req.Params["creditId"].(string)
			if id == "" {
				id = "rc_1"
			}
			calls, err := os.OpenFile(filepath.Join(home, "fake-reset-calls"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
			if err != nil {
				panic(err)
			}
			_, _ = calls.WriteString(id + "\n")
			_ = calls.Close()
			_ = os.WriteFile(filepath.Join(home, "fake-reset-consumed"), []byte(id), 0o600)
			_ = enc.Encode(map[string]any{
				"id":     *req.ID,
				"result": map[string]any{"outcome": "reset"},
			})
		default:
			_ = enc.Encode(map[string]any{"id": *req.ID, "error": map[string]any{"code": -32601, "message": "unknown method"}})
		}
	}
}

// Install puts a copy of the running test binary on PATH as codex, with a
// throwaway default CODEX_HOME and peeragent state folder, and returns its
// folder and the JSON-lines record of its calls. The test's TestMain hands
// over to Main when IsCodex.
func Install(t *testing.T) (binDir, recordPath string) {
	t.Helper()
	dir := t.TempDir()
	binDir = filepath.Join(dir, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	name := "codex"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	bin, err := os.ReadFile(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(binDir, name), bin, 0o755); err != nil {
		t.Fatal(err)
	}
	recordPath = filepath.Join(dir, "calls.jsonl")
	t.Setenv("FAKE_CODEX_RECORD", recordPath)
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CODEX_HOME", filepath.Join(dir, "empty-default-home"))
	t.Setenv("PEERAGENT_STATE_DIR", filepath.Join(dir, "state"))
	return binDir, recordPath
}
