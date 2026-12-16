package codexpool

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/nklisch/peeragent/internal/accountpool"
	"github.com/nklisch/peeragent/internal/executil"
	"github.com/nklisch/peeragent/internal/termtext"
)

// Test seams.
var (
	lookPath    = exec.LookPath
	runningJobs = RunningJobs
	probeCodex  = ProbeAccount
	loginCodex  = Login
	resetCodex  = ConsumeResetCredit
)

// LoginOptions configure a `codex login` run for a pool account.
type LoginOptions struct {
	CodexHome  string
	DeviceAuth bool
	// KeepBrowserClosed stops codex from opening a browser itself; the
	// caller shows the sign-in address instead (the pool page does).
	KeepBrowserClosed bool
	Stdin             io.Reader
	// Output gets what `codex login` prints, as plain text unless Passthrough.
	Output io.Writer
	// Passthrough hands Output Codex's bytes untouched, colors included: for
	// an interactive terminal only.
	Passthrough bool
	// OnPrompt is called each time the sign-in address or code is read from
	// Codex's output, with every field read so far.
	OnPrompt func(SignInPrompt)
}

// Login runs `codex login` (or `codex login --device-auth`) with CODEX_HOME
// pointed at opts.CodexHome. peeragent never reads, parses, or prints auth.json.
func Login(ctx context.Context, opts LoginOptions) error {
	path, err := lookPath("codex")
	if err != nil {
		return errors.New("codex CLI not found in PATH")
	}
	args := []string{"login"}
	if opts.DeviceAuth {
		args = append(args, "--device-auth")
	}
	cmd := exec.Command(path, args...)
	cmd.Env = CodexEnv(os.Environ(), opts.CodexHome)
	if opts.KeepBrowserClosed && runtime.GOOS != "windows" && runtime.GOOS != "darwin" {
		// Codex opens the browser through $BROWSER first; `true` opens nothing.
		cmd.Env = append(cmd.Env, "BROWSER=true")
	}
	if opts.Stdin != nil {
		cmd.Stdin = opts.Stdin
	}
	reader := newPromptReader(opts.Output, opts.Passthrough, opts.DeviceAuth, opts.OnPrompt)
	cmd.Stdout = reader
	cmd.Stderr = reader
	owned, err := executil.StartOwned(cmd)
	if err != nil {
		return fmt.Errorf("start codex login: %w", err)
	}
	select {
	case <-owned.Exited():
	case <-ctx.Done():
		_ = owned.Stop()
	}
	reapErr := owned.Reap()
	reader.flush()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if reapErr != nil {
		if line := reader.failureLine(); line != "" {
			return fmt.Errorf("codex login did not finish: %s (%w)", line, reapErr)
		}
		return fmt.Errorf("codex login did not finish: %w", reapErr)
	}
	return nil
}

// CodexEnv returns base with CODEX_HOME set to codexHome and ambient
// CODEX_API_KEY removed so the pool account's own sign-in is used.
func CodexEnv(base []string, codexHome string) []string {
	out := make([]string, 0, len(base)+1)
	for _, entry := range base {
		name, _, _ := strings.Cut(entry, "=")
		key := name
		if runtime.GOOS == "windows" {
			key = strings.ToUpper(key)
		}
		if key == "CODEX_HOME" || key == "CODEX_API_KEY" {
			continue
		}
		out = append(out, entry)
	}
	if codexHome != "" {
		out = append(out, "CODEX_HOME="+codexHome)
	}
	return out
}

// ProbeResult is what `codex app-server` reported for one CODEX_HOME.
type ProbeResult struct {
	Outcome  accountpool.Outcome
	Email    string
	PlanType string
	Readings *Readings
}

// ProbeAccount queries `codex app-server --listen stdio://` for account
// identity and live rate-limit windows (5-hour and weekly) plus reset credits,
// without touching auth.json. Falls back to `codex login status` if app-server
// is unavailable.
func ProbeAccount(ctx context.Context, codexHome string) (ProbeResult, error) {
	path, err := lookPath("codex")
	if err != nil {
		return ProbeResult{Outcome: accountpool.Outcome{Kind: accountpool.KindFailed, Message: "codex CLI not found in PATH"}}, errors.New("codex CLI not found in PATH")
	}
	began := time.Now().UTC()
	res, err := probeViaAppServer(ctx, path, codexHome, began)
	if err == nil && res.Outcome.Kind == accountpool.KindSignIn {
		// Wait for Codex to finish renewing before starting another usage read.
		// Sending these two requests together races the old sign-in.
		_, renewErr := runAppServerSession(ctx, path, codexHome, []map[string]any{
			{"jsonrpc": "2.0", "id": 2, "method": "account/read", "params": map[string]any{"refreshToken": true}},
		})
		if renewErr != nil {
			if ctx.Err() != nil {
				return ProbeResult{Outcome: accountpool.Outcome{Kind: accountpool.KindInterrupted, Message: ctx.Err().Error()}}, ctx.Err()
			}
			return failedUsage(), errors.New("Codex could not check sign-in renewal")
		}
		res, err = probeViaAppServer(ctx, path, codexHome, time.Now().UTC())
		if err != nil && ctx.Err() != nil {
			return ProbeResult{Outcome: accountpool.Outcome{Kind: accountpool.KindInterrupted, Message: ctx.Err().Error()}}, ctx.Err()
		}
		return res, err
	}
	if err == nil {
		return res, nil
	}
	if ctx.Err() != nil {
		return ProbeResult{Outcome: accountpool.Outcome{Kind: accountpool.KindInterrupted, Message: ctx.Err().Error()}}, ctx.Err()
	}
	// Fallback when app-server is unsupported (e.g., older Codex CLI or a
	// minimal stand-in binary that only implements `login status`).
	if statusErr := checkLoginStatus(ctx, codexHome); statusErr == nil {
		return ProbeResult{Outcome: accountpool.Outcome{Kind: accountpool.KindSuccess}}, nil
	} else if errors.Is(statusErr, errNotLoggedIn) {
		return ProbeResult{Outcome: accountpool.Outcome{Kind: accountpool.KindSignIn, Message: "not signed in"}}, nil
	}
	return ProbeResult{Outcome: accountpool.Outcome{Kind: accountpool.KindFailed, Message: "Codex usage unavailable"}}, errors.New("Codex usage unavailable")
}

var errNotLoggedIn = errors.New("not logged in")

func checkLoginStatus(ctx context.Context, codexHome string) error {
	path, err := lookPath("codex")
	if err != nil {
		return err
	}
	cmd := exec.Command(path, "login", "status")
	cmd.Env = CodexEnv(os.Environ(), codexHome)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	owned, err := executil.StartOwned(cmd)
	if err != nil {
		return err
	}
	select {
	case <-owned.Exited():
	case <-ctx.Done():
		_ = owned.Stop()
	}
	reapErr := owned.Reap()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	text := strings.ToLower(strings.TrimSpace(termtext.Strip(out.String())))
	if reapErr == nil {
		if strings.Contains(text, "not logged in") {
			return errNotLoggedIn
		}
		return nil
	}
	if strings.Contains(text, "not logged in") || strings.Contains(text, "logged out") {
		return errNotLoggedIn
	}
	return reapErr
}

// rpcEnvelope is a minimal JSON-RPC 2.0 response line from codex app-server.
type rpcEnvelope struct {
	ID     *int            `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func runAppServerSession(ctx context.Context, codexPath, codexHome string, requests []map[string]any) (map[int]rpcEnvelope, error) {
	cmd := exec.Command(codexPath, "app-server", "--listen", "stdio://")
	cmd.Env = CodexEnv(os.Environ(), codexHome)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	cmd.Stderr = io.Discard
	owned, err := executil.StartOwned(cmd)
	if err != nil {
		return nil, fmt.Errorf("start codex app-server: %w", err)
	}
	defer func() {
		_ = stdin.Close()
		_ = owned.Stop()
		_ = owned.Reap()
	}()

	writeMsg := func(msg map[string]any) error {
		line, err := json.Marshal(msg)
		if err != nil {
			return err
		}
		_, err = stdin.Write(append(line, '\n'))
		return err
	}

	type readResult struct {
		responses map[int]rpcEnvelope
		err       error
	}
	wantIDs := map[int]bool{1: true}
	for _, r := range requests {
		if id, ok := r["id"].(int); ok {
			wantIDs[id] = true
		}
	}

	if err := writeMsg(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "initialize",
		"params":  map[string]any{"clientInfo": map[string]any{"name": "peeragent", "version": "1.0"}},
	}); err != nil {
		return nil, err
	}

	done := make(chan readResult, 1)
	go func() {
		scanner := bufio.NewScanner(stdout)
		scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
		got := map[int]rpcEnvelope{}
		initializedSent := false
		for scanner.Scan() {
			var env rpcEnvelope
			if json.Unmarshal(scanner.Bytes(), &env) != nil || env.ID == nil {
				continue
			}
			id := *env.ID
			got[id] = env
			if id == 1 && !initializedSent {
				initializedSent = true
				if env.Error != nil {
					done <- readResult{got, errors.New("codex app-server initialization failed")}
					return
				}
				if err := writeMsg(map[string]any{"jsonrpc": "2.0", "method": "initialized", "params": map[string]any{}}); err != nil {
					done <- readResult{got, err}
					return
				}
				for _, req := range requests {
					if err := writeMsg(req); err != nil {
						done <- readResult{got, err}
						return
					}
				}
			}
			allGot := true
			for wid := range wantIDs {
				if _, ok := got[wid]; !ok {
					allGot = false
					break
				}
			}
			if allGot {
				done <- readResult{got, nil}
				return
			}
		}
		if err := scanner.Err(); err != nil {
			done <- readResult{got, err}
			return
		}
		done <- readResult{got, errors.New("codex app-server exited before answering")}
	}()

	select {
	case res := <-done:
		return res.responses, res.err
	case <-ctx.Done():
		_ = owned.Stop()
		return nil, ctx.Err()
	}
}

func failedUsage() ProbeResult {
	return ProbeResult{Outcome: accountpool.Outcome{Kind: accountpool.KindFailed, Message: "Codex usage read failed"}}
}

func probeViaAppServer(ctx context.Context, codexPath, codexHome string, began time.Time) (ProbeResult, error) {
	reqs := []map[string]any{
		{"jsonrpc": "2.0", "id": 2, "method": "account/read", "params": map[string]any{}},
		{"jsonrpc": "2.0", "id": 3, "method": "account/rateLimits/read", "params": map[string]any{}},
	}
	resps, err := runAppServerSession(ctx, codexPath, codexHome, reqs)
	if err != nil {
		return failedUsage(), err
	}
	out := ProbeResult{Outcome: accountpool.Outcome{Kind: accountpool.KindSuccess}}

	if accResp, ok := resps[2]; ok {
		if accResp.Error != nil {
			if outcome, matched := classifyRPCError(accResp.Error.Code, accResp.Error.Message); matched {
				out.Outcome = outcome
				return out, nil
			}
		} else {
			signedIn, email, planType, parseErr := ParseAccountResponse(accResp.Result)
			if parseErr == nil {
				out.Email = strings.ToLower(strings.TrimSpace(email))
				out.PlanType = planType
				if !signedIn {
					out.Outcome = accountpool.Outcome{Kind: accountpool.KindSignIn, Message: "not signed in"}
					return out, nil
				}
			}
		}
	}

	if rlResp, ok := resps[3]; ok {
		if rlResp.Error != nil {
			if outcome, matched := classifyRPCError(rlResp.Error.Code, rlResp.Error.Message); matched {
				out.Outcome = outcome
				return out, nil
			}
		} else if readings, err := ParseRateLimitsResponse(rlResp.Result, began); err == nil && len(readings.Groups[QuotaGroupCodex].Windows) > 0 {
			if readings.ResetOptions != nil && readings.ResetOptions.PlanType == "" && out.PlanType != "" {
				readings.ResetOptions.PlanType = out.PlanType
			}
			out.Readings = &readings
		}
	}
	if out.Readings == nil {
		out.Outcome = failedUsage().Outcome
	}
	return out, nil
}

var (
	authStatusPattern = regexp.MustCompile(`(?i)(?:^|\b)(?:http(?:/[0-9.]+)?\s+401\b|status(?:\s+code)?\s*[:=]?\s*401\b|401\s+unauthorized\b|\(code\s+401\)|error\s+401\b)`)
	waitStatusPattern = regexp.MustCompile(`(?i)(?:^|\b)(?:http(?:/[0-9.]+)?\s+429\b|status(?:\s+code)?\s*[:=]?\s*429\b|429\s+too\s+many\s+requests\b|\(code\s+429\)|error\s+429\b)`)
)

// classifyRPCError gives explicit HTTP-style codes precedence before matching
// specific error diagnostics, so a wait message containing digits like "401"
// is never mistaken for an authentication failure.
func classifyRPCError(code int, msg string) (accountpool.Outcome, bool) {
	switch code {
	case 401:
		return accountpool.Outcome{Kind: accountpool.KindSignIn, Message: "Codex sign-in required"}, true
	case 429:
		return accountpool.Outcome{
			Kind:       accountpool.KindBusy,
			Message:    "Codex asked to wait before reading usage again",
			RetryDelay: accountpool.ParseWaitDelay(msg),
		}, true
	}
	if isAuthError(msg) {
		return accountpool.Outcome{Kind: accountpool.KindSignIn, Message: "Codex sign-in required"}, true
	}
	if isWaitError(msg) {
		return accountpool.Outcome{
			Kind:       accountpool.KindBusy,
			Message:    "Codex asked to wait before reading usage again",
			RetryDelay: accountpool.ParseWaitDelay(msg),
		}, true
	}
	return accountpool.Outcome{}, false
}

func isAuthError(msg string) bool {
	lower := strings.ToLower(msg)
	return strings.Contains(lower, "authentication required") ||
		strings.Contains(lower, "not logged in") ||
		strings.Contains(lower, "token_revoked") ||
		strings.Contains(lower, "sign in") ||
		strings.Contains(lower, "unauthorized") ||
		authStatusPattern.MatchString(msg)
}

func isWaitError(msg string) bool {
	lower := strings.ToLower(msg)
	return waitStatusPattern.MatchString(msg) ||
		strings.Contains(lower, "rate limit") ||
		strings.Contains(lower, "too many requests") ||
		strings.Contains(lower, "try again")
}

// ParseAccountResponse decodes `account/read`'s JSON result.
func ParseAccountResponse(raw []byte) (signedIn bool, email, planType string, err error) {
	var resp struct {
		Account *struct {
			Type     string `json:"type"`
			Email    string `json:"email"`
			PlanType string `json:"planType"`
		} `json:"account"`
		RequiresOpenaiAuth bool `json:"requiresOpenaiAuth"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return false, "", "", err
	}
	if resp.Account == nil {
		return !resp.RequiresOpenaiAuth, "", "", nil
	}
	return true, resp.Account.Email, resp.Account.PlanType, nil
}

type rateLimitWindowPayload struct {
	UsedPercent        float64 `json:"usedPercent"`
	WindowDurationMins int     `json:"windowDurationMins"`
	ResetsAt           *int64  `json:"resetsAt"`
}

type rateLimitSnapshotPayload struct {
	LimitID              string                  `json:"limitId"`
	Primary              *rateLimitWindowPayload `json:"primary"`
	Secondary            *rateLimitWindowPayload `json:"secondary"`
	Credits              *CreditsInfo            `json:"credits"`
	PlanType             string                  `json:"planType"`
	SpendControlReached  bool                    `json:"spendControlReached"`
	RateLimitReachedType string                  `json:"rateLimitReachedType"`
}

type rateLimitsResponsePayload struct {
	OrdinaryUsageAllowed *bool                               `json:"ordinaryUsageAllowed"`
	RateLimits           *rateLimitSnapshotPayload           `json:"rateLimits"`
	RateLimitsByLimitID  map[string]rateLimitSnapshotPayload `json:"rateLimitsByLimitId"`
	RateLimitResetCredit *struct {
		AvailableCount int `json:"availableCount"`
		Credits        []struct {
			ID          string `json:"id"`
			ResetType   string `json:"resetType"`
			Status      string `json:"status"`
			GrantedAt   int64  `json:"grantedAt"`
			ExpiresAt   *int64 `json:"expiresAt"`
			Title       string `json:"title"`
			Description string `json:"description"`
		} `json:"credits"`
	} `json:"rateLimitResetCredits"`
}

// ParseRateLimitsResponse decodes `account/rateLimits/read`'s JSON result into
// the shared Readings + ResetOptions structure.
func ParseRateLimitsResponse(raw []byte, at time.Time) (Readings, error) {
	var payload rateLimitsResponsePayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		return Readings{}, errors.New("codex rate-limit response is not the JSON expected")
	}
	snap := payload.RateLimits
	// A model-specific snapshot cannot stand in for the shared group.
	if byID, ok := payload.RateLimitsByLimitID["codex"]; ok {
		snap = &byID
	}
	if snap != nil && snap.LimitID != "" && snap.LimitID != QuotaGroupCodex {
		snap = nil
	}
	if snap == nil {
		return Readings{}, errors.New("codex answer carries no rateLimits snapshot")
	}
	var windows []Window
	addWindow := func(w *rateLimitWindowPayload, fallbackName string) {
		if w == nil {
			return
		}
		name := classifyWindow(w.WindowDurationMins, fallbackName)
		remaining := 1.0 - w.UsedPercent/100.0
		if remaining < 0 {
			remaining = 0
		}
		if remaining > 1 {
			remaining = 1
		}
		win := Window{
			ID:       "codex-" + name,
			Window:   name,
			Fraction: remaining,
		}
		if w.ResetsAt != nil && *w.ResetsAt > 0 {
			win.ResetAt = time.Unix(*w.ResetsAt, 0).UTC()
		}
		windows = append(windows, win)
	}
	addWindow(snap.Primary, "5h")
	addWindow(snap.Secondary, "weekly")
	// Order weekly first, then 5h, then any other window (matches agypool).
	slices.SortStableFunc(windows, func(a, b Window) int {
		return windowOrder(a.Window) - windowOrder(b.Window)
	})

	opts := &ResetOptions{PlanType: snap.PlanType}
	if snap.Credits != nil && (snap.Credits.HasCredits || snap.Credits.Unlimited || snap.Credits.Balance != "") {
		c := *snap.Credits
		opts.Credits = &c
	}
	if rc := payload.RateLimitResetCredit; rc != nil {
		opts.AvailableResets = rc.AvailableCount
		for _, item := range rc.Credits {
			if item.Status != "" && item.Status != "available" {
				continue
			}
			c := ResetCredit{
				ID:          item.ID,
				Title:       item.Title,
				Description: item.Description,
				Status:      item.Status,
			}
			if item.GrantedAt > 0 {
				c.GrantedAt = time.Unix(item.GrantedAt, 0).UTC()
			}
			if item.ExpiresAt != nil && *item.ExpiresAt > 0 {
				c.ExpiresAt = time.Unix(*item.ExpiresAt, 0).UTC()
			}
			opts.ResetCredits = append(opts.ResetCredits, c)
		}
		if opts.AvailableResets == 0 && len(opts.ResetCredits) > 0 {
			opts.AvailableResets = len(opts.ResetCredits)
		}
	}
	if opts.PlanType == "" && opts.Credits == nil && opts.AvailableResets == 0 && len(opts.ResetCredits) == 0 {
		opts = nil
	}

	out := Readings{
		Groups:       map[string]GroupQuota{},
		ResetOptions: opts,
		At:           at.UTC(),
	}
	if len(windows) > 0 {
		out.Groups[QuotaGroupCodex] = GroupQuota{Windows: windows}
	}
	return out, nil
}

func classifyWindow(durationMins int, fallback string) string {
	switch {
	case durationMins >= 6*24*60:
		return "weekly"
	case durationMins == 24*60:
		return "daily"
	case durationMins >= 240 && durationMins <= 360:
		return "5h"
	case durationMins >= 60 && durationMins%60 == 0:
		return fmt.Sprintf("%dh", durationMins/60)
	case durationMins > 0:
		return fmt.Sprintf("%dm", durationMins)
	default:
		return fallback
	}
}

func windowOrder(window string) int {
	switch window {
	case "weekly":
		return 0
	case "5h":
		return 1
	case "daily":
		return 2
	default:
		return 3
	}
}

// ResetOutcome is what `account/rateLimitResetCredit/consume` returned.
type ResetOutcome struct {
	// Outcome is "reset", "nothingToReset", "noCredit", or "alreadyRedeemed".
	Outcome string
}

// ConsumeResetCredit redeems one granted Codex rate-limit reset credit via the
// official `account/rateLimitResetCredit/consume` RPC on `codex app-server`.
// Automatic claims always supply the exact approved credit ID.
func ConsumeResetCredit(ctx context.Context, codexHome, creditID string) (ResetOutcome, error) {
	path, err := lookPath("codex")
	if err != nil {
		return ResetOutcome{}, errors.New("codex CLI not found in PATH")
	}
	params := map[string]any{"idempotencyKey": newUUIDv4()}
	if strings.TrimSpace(creditID) != "" {
		params["creditId"] = strings.TrimSpace(creditID)
	}
	reqs := []map[string]any{
		{"jsonrpc": "2.0", "id": 2, "method": "account/rateLimitResetCredit/consume", "params": params},
	}
	resps, err := runAppServerSession(ctx, path, codexHome, reqs)
	if err != nil {
		return ResetOutcome{}, err
	}
	resp, ok := resps[2]
	if !ok {
		return ResetOutcome{}, errors.New("codex app-server gave no answer to rateLimitResetCredit/consume")
	}
	if resp.Error != nil {
		return ResetOutcome{}, errors.New("Codex declined the reset request")
	}
	var decoded struct {
		Outcome string `json:"outcome"`
	}
	if err := json.Unmarshal(resp.Result, &decoded); err != nil || decoded.Outcome == "" {
		return ResetOutcome{}, errors.New("codex app-server returned an unexpected reset response")
	}
	return ResetOutcome{Outcome: decoded.Outcome}, nil
}

func newUUIDv4() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}
