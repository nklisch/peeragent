package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/nklisch/peeragent/internal/claude"
	"github.com/nklisch/peeragent/internal/jobs"
)

// registeredSession stays private inside peeragent's 0700 sessions folder
// (files mode 0600). Tokens never appear in SessionSummary, CLI output, or logs.
type registeredSession struct {
	Name         string    `json:"name"`
	SessionID    string    `json:"session_id,omitempty"`
	ClaudeSocket string    `json:"claude_socket"`
	ClaudeToken  string    `json:"claude_token"`
	LastSeenAt   time.Time `json:"last_seen_at"`
}

// SessionSummary is the public view of a registered Claude Code orchestrator.
type SessionSummary struct {
	Name       string    `json:"name"`
	SessionID  string    `json:"session_id,omitempty"`
	LastSeenAt time.Time `json:"last_seen_at"`
}

// claudeSessionMeta decodes only public metadata from Claude Code's own
// <claude-config>/sessions/*.json files; .key files are never read.
type claudeSessionMeta struct {
	SessionID           string `json:"sessionId"`
	MessagingSocketPath string `json:"messagingSocketPath"`
	Name                string `json:"name"`
	UpdatedAt           int64  `json:"updatedAt"`
}

var (
	errSessionNotFound  = errors.New("registered Claude session not found")
	errSessionAmbiguous = errors.New("multiple live Claude sessions share that name")
)

const sessionProbeTimeout = 500 * time.Millisecond

func isClaudeCodeEnv() bool {
	if os.Getenv("PEERAGENT_JOB_ID") != "" || os.Getenv("PEERAGENT_JOB_DIR") != "" {
		return false
	}
	return os.Getenv("CLAUDECODE") == "1" &&
		os.Getenv("CODEX_THREAD_ID") == "" &&
		os.Getenv("CODEX_SESSION_ID") == "" &&
		os.Getenv("ANTIGRAVITY_AGENT") == ""
}

func sessionRegistryDir() (string, error) {
	root, err := jobs.StateRoot()
	if err != nil {
		return "", err
	}
	return filepath.Join(root, "sessions"), nil
}

func sessionFileName(socket string) string {
	sum := sha256.Sum256([]byte(filepath.Clean(socket)))
	return hex.EncodeToString(sum[:]) + ".json"
}

func isASCIIDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func readClaudeSessionMeta(path string) (claudeSessionMeta, bool) {
	if !strings.HasSuffix(path, ".json") {
		return claudeSessionMeta{}, false
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return claudeSessionMeta{}, false
	}
	var meta claudeSessionMeta
	if err := json.Unmarshal(data, &meta); err != nil {
		return claudeSessionMeta{}, false
	}
	return meta, true
}

func cleanNonEmptyPath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	return filepath.Clean(p)
}

func matchesClaudeSessionMeta(meta claudeSessionMeta, sessionID, socket string) (both bool, matched bool, conflict bool) {
	recID := strings.TrimSpace(meta.SessionID)
	envID := strings.TrimSpace(sessionID)
	recSock := cleanNonEmptyPath(meta.MessagingSocketPath)
	envSock := cleanNonEmptyPath(socket)

	if envID != "" && recID != "" && recID != envID {
		return false, false, true
	}
	if envSock != "" && recSock != "" && recSock != envSock {
		return false, false, true
	}
	idMatch := envID != "" && recID == envID
	sockMatch := envSock != "" && recSock == envSock
	return idMatch && sockMatch, idMatch || sockMatch, false
}

// resolveClaudeSessionName finds the session's display name as Claude Code
// shows it in cross-session listings: first from <claude-config>/sessions/*.json
// (preferring <CLAUDE_PID>.json when present), then CLAUDE_CODE_SESSION_NAME /
// CLAUDE_SESSION_NAME, then falling back to the session id (or socket basename).
func resolveClaudeSessionName(pid, sessionID, socket string) string {
	if cfgDir := claude.ConfigDir(); cfgDir != "" {
		sessionsDir := filepath.Join(cfgDir, "sessions")
		if isASCIIDigits(pid) {
			if meta, ok := readClaudeSessionMeta(filepath.Join(sessionsDir, pid+".json")); ok {
				_, matched, conflict := matchesClaudeSessionMeta(meta, sessionID, socket)
				if !conflict && (matched || (sessionID == "" && socket == "")) {
					if name := strings.TrimSpace(meta.Name); name != "" {
						return name
					}
				}
			}
		}
		if entries, err := os.ReadDir(sessionsDir); err == nil {
			var best claudeSessionMeta
			bestScore := 0
			for _, entry := range entries {
				if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
					continue
				}
				meta, ok := readClaudeSessionMeta(filepath.Join(sessionsDir, entry.Name()))
				if !ok || strings.TrimSpace(meta.Name) == "" {
					continue
				}
				both, matched, conflict := matchesClaudeSessionMeta(meta, sessionID, socket)
				if conflict || !matched {
					continue
				}
				score := 1
				if both {
					score = 2
				}
				if score > bestScore || (score == bestScore && meta.UpdatedAt > best.UpdatedAt) {
					best = meta
					bestScore = score
				}
			}
			if bestScore > 0 {
				return strings.TrimSpace(best.Name)
			}
		}
	}
	for _, envKey := range []string{"CLAUDE_CODE_SESSION_NAME", "CLAUDE_SESSION_NAME"} {
		if name := strings.TrimSpace(os.Getenv(envKey)); name != "" {
			return name
		}
	}
	if id := strings.TrimSpace(sessionID); id != "" {
		return id
	}
	base := filepath.Base(cleanNonEmptyPath(socket))
	return strings.TrimSuffix(base, ".sock")
}

// CurrentClaudeSessionName returns the invoking Claude Code session's name, or
// "" when peeragent is not running directly inside a Claude Code session.
func CurrentClaudeSessionName() string {
	if !isClaudeCodeEnv() {
		return ""
	}
	socket := strings.TrimSpace(os.Getenv("CLAUDE_CODE_MESSAGING_SOCKET"))
	sessionID := strings.TrimSpace(os.Getenv("CLAUDE_CODE_SESSION_ID"))
	if socket == "" && sessionID == "" {
		return ""
	}
	return resolveClaudeSessionName(strings.TrimSpace(os.Getenv("CLAUDE_PID")), sessionID, socket)
}

// RegisterCurrentClaudeSession records the active Claude Code session's name,
// inbox socket, token, and session id in peeragent's private session registry.
func RegisterCurrentClaudeSession() error {
	if !isClaudeCodeEnv() {
		return nil
	}
	socket := strings.TrimSpace(os.Getenv("CLAUDE_CODE_MESSAGING_SOCKET"))
	token := strings.TrimSpace(os.Getenv("CLAUDE_CODE_MESSAGING_TOKEN"))
	if socket == "" || token == "" {
		return nil
	}
	sessionID := strings.TrimSpace(os.Getenv("CLAUDE_CODE_SESSION_ID"))
	pid := strings.TrimSpace(os.Getenv("CLAUDE_PID"))
	name := resolveClaudeSessionName(pid, sessionID, socket)
	return registerClaudeSession(registeredSession{
		Name:         name,
		SessionID:    sessionID,
		ClaudeSocket: filepath.Clean(socket),
		ClaudeToken:  token,
		LastSeenAt:   time.Now().UTC(),
	})
}

func registerClaudeSession(entry registeredSession) error {
	dir, err := sessionRegistryDir()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	_ = os.Chmod(dir, 0o700)
	return jobs.WithFileLock(filepath.Join(dir, "lock"), func() error {
		targetName := sessionFileName(entry.ClaudeSocket)
		entries, err := os.ReadDir(dir)
		if err != nil {
			return err
		}
		for _, item := range entries {
			if item.IsDir() || !strings.HasSuffix(item.Name(), ".json") || item.Name() == targetName {
				continue
			}
			path := filepath.Join(dir, item.Name())
			existing, ok := readRegisteredSessionFile(path)
			if !ok {
				continue
			}
			sameSocket := cleanNonEmptyPath(existing.ClaudeSocket) == cleanNonEmptyPath(entry.ClaudeSocket)
			sameSession := entry.SessionID != "" && existing.SessionID == entry.SessionID
			if sameSocket || sameSession {
				_ = os.Remove(path)
			}
		}
		data, err := json.Marshal(entry)
		if err != nil {
			return err
		}
		targetPath := filepath.Join(dir, targetName)
		if err := jobs.AtomicWriteFile(targetPath, append(data, '\n'), 0o600); err != nil {
			return err
		}
		_ = os.Chmod(targetPath, 0o600)
		return nil
	})
}

func readRegisteredSessionFile(path string) (registeredSession, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return registeredSession{}, false
	}
	var entry registeredSession
	if err := json.Unmarshal(data, &entry); err != nil {
		return registeredSession{}, false
	}
	return entry, true
}

// registeredLauncher is the registered session with this id, else the one on
// this socket. It takes no lock: files are replaced whole, and a sandboxed job
// may read the registry but not write to it.
func registeredLauncher(sessionID, socket string) (registeredSession, bool) {
	dir, err := sessionRegistryDir()
	if err != nil {
		return registeredSession{}, false
	}
	if sessionID != "" {
		var latest registeredSession
		paths, _ := filepath.Glob(filepath.Join(dir, "*.json"))
		for _, path := range paths {
			entry, ok := readRegisteredSessionFile(path)
			if ok && entry.SessionID == sessionID && entry.LastSeenAt.After(latest.LastSeenAt) {
				latest = entry
			}
		}
		if latest.ClaudeSocket != "" {
			return latest, true
		}
	}
	if socket == "" {
		return registeredSession{}, false
	}
	entry, ok := readRegisteredSessionFile(filepath.Join(dir, sessionFileName(socket)))
	return entry, ok && cleanNonEmptyPath(entry.ClaudeSocket) == cleanNonEmptyPath(socket)
}

// socketGone says no session listens on socket any more: it is refused or does
// not exist. A slow machine's timeout or a canceled command proves nothing.
func socketGone(ctx context.Context, socket string) bool {
	if strings.TrimSpace(socket) == "" {
		return true
	}
	probeCtx, cancel := context.WithTimeout(ctx, sessionProbeTimeout)
	defer cancel()
	conn, err := (&net.Dialer{Timeout: sessionProbeTimeout}).DialContext(probeCtx, "unix", socket)
	if err == nil {
		_ = conn.Close()
		return false
	}
	return errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, fs.ErrNotExist)
}

type storedSessionFile struct {
	fileName string
	entry    registeredSession
}

func readLiveSessions(ctx context.Context) ([]registeredSession, error) {
	dir, err := sessionRegistryDir()
	if err != nil {
		return nil, err
	}
	if _, err := os.Stat(dir); errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}

	var snapshot []storedSessionFile
	if err := jobs.WithFileLock(filepath.Join(dir, "lock"), func() error {
		items, err := os.ReadDir(dir)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		for _, item := range items {
			if item.IsDir() || !strings.HasSuffix(item.Name(), ".json") {
				continue
			}
			entry, ok := readRegisteredSessionFile(filepath.Join(dir, item.Name()))
			if !ok {
				continue
			}
			snapshot = append(snapshot, storedSessionFile{fileName: item.Name(), entry: entry})
		}
		return nil
	}); err != nil {
		return nil, err
	}

	var live []registeredSession
	var dead []storedSessionFile
	for _, item := range snapshot {
		if item.entry.ClaudeSocket == "" || item.entry.ClaudeToken == "" || socketGone(ctx, item.entry.ClaudeSocket) {
			dead = append(dead, item)
			continue
		}
		live = append(live, item.entry)
	}

	if len(dead) > 0 {
		_ = pruneDeadSessions(dir, dead)
	}

	sort.Slice(live, func(i, j int) bool {
		if !live[i].LastSeenAt.Equal(live[j].LastSeenAt) {
			return live[i].LastSeenAt.After(live[j].LastSeenAt)
		}
		if live[i].Name != live[j].Name {
			return live[i].Name < live[j].Name
		}
		return live[i].SessionID < live[j].SessionID
	})
	return live, nil
}

func pruneDeadSessions(dir string, dead []storedSessionFile) error {
	return jobs.WithFileLock(filepath.Join(dir, "lock"), func() error {
		for _, item := range dead {
			path := filepath.Join(dir, item.fileName)
			current, ok := readRegisteredSessionFile(path)
			if !ok {
				continue
			}
			// Only drop if the file has not been refreshed by a newer registration.
			if current.ClaudeSocket == item.entry.ClaudeSocket && current.LastSeenAt.Equal(item.entry.LastSeenAt) {
				_ = os.Remove(path)
			}
		}
		return nil
	})
}

func dropSessionIfDead(ctx context.Context, entry registeredSession) {
	if !socketGone(ctx, entry.ClaudeSocket) {
		return
	}
	dir, err := sessionRegistryDir()
	if err != nil {
		return
	}
	_ = pruneDeadSessions(dir, []storedSessionFile{{
		fileName: sessionFileName(entry.ClaudeSocket),
		entry:    entry,
	}})
}

// ListRegisteredSessions returns the live registered Claude Code sessions
// without any secret tokens or socket paths, pruning entries whose sockets no
// longer accept connections.
func ListRegisteredSessions(ctx context.Context) ([]SessionSummary, error) {
	live, err := readLiveSessions(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]SessionSummary, 0, len(live))
	for _, entry := range live {
		out = append(out, SessionSummary{
			Name:       entry.Name,
			SessionID:  entry.SessionID,
			LastSeenAt: entry.LastSeenAt,
		})
	}
	return out, nil
}

func lookupRegisteredSession(ctx context.Context, target string) (registeredSession, error) {
	target = strings.TrimSpace(target)
	if target == "" {
		return registeredSession{}, fmt.Errorf("%w: empty target name", errSessionNotFound)
	}
	live, err := readLiveSessions(ctx)
	if err != nil {
		return registeredSession{}, err
	}
	pick := func(matches []registeredSession) (registeredSession, error) {
		if len(matches) == 1 {
			return matches[0], nil
		}
		ids := make([]string, 0, len(matches))
		for _, m := range matches {
			if m.SessionID != "" {
				ids = append(ids, m.SessionID)
			} else {
				ids = append(ids, m.Name)
			}
		}
		return registeredSession{}, fmt.Errorf("%w %q (%s); address one by session id", errSessionAmbiguous, target, strings.Join(ids, ", "))
	}

	var exactName, exactID, foldName []registeredSession
	for _, entry := range live {
		if entry.Name == target {
			exactName = append(exactName, entry)
		}
		if entry.SessionID != "" && entry.SessionID == target {
			exactID = append(exactID, entry)
		}
		if strings.EqualFold(entry.Name, target) {
			foldName = append(foldName, entry)
		}
	}
	if len(exactName) > 0 {
		return pick(exactName)
	}
	if len(exactID) > 0 {
		return pick(exactID)
	}
	if len(foldName) > 0 {
		return pick(foldName)
	}
	return registeredSession{}, fmt.Errorf("%w: no live registered Claude session named %q (run peeragent sessions to list live sessions)", errSessionNotFound, target)
}

// FormatSessionsText renders the live registered orchestrators as a human table.
func FormatSessionsText(sessions []SessionSummary, now time.Time) string {
	if len(sessions) == 0 {
		return "no registered Claude sessions\n"
	}
	var out bytes.Buffer
	w := tabwriter.NewWriter(&out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "NAME\tSESSION_ID\tLAST_SEEN")
	for _, s := range sessions {
		id := s.SessionID
		if id == "" {
			id = "-"
		}
		lastSeen := "unknown"
		if !s.LastSeenAt.IsZero() {
			lastSeen = fmt.Sprintf("%s (%s ago)", s.LastSeenAt.UTC().Format(time.RFC3339), jobs.FormatAge(now.Sub(s.LastSeenAt)))
		}
		fmt.Fprintf(w, "%s\t%s\t%s\n", labelPart(s.Name), labelPart(id), lastSeen)
	}
	_ = w.Flush()
	return out.String()
}
