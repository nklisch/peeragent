package claude

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/nklisch/peeragent/internal/jobs"
)

// ConfigDir is the interactive client's home, separate from pool logins.
func ConfigDir() string {
	if dir := strings.TrimSpace(os.Getenv("CLAUDE_CONFIG_DIR")); dir != "" {
		return dir
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".claude")
}

// LiveSessions reads only Claude Code's per-process metadata, never the
// adjacent key files or project transcripts. Exited clients can leave files.
func LiveSessions() ([]string, error) {
	root := ConfigDir()
	if root == "" {
		return nil, errors.New("cannot locate Claude Code's session directory")
	}
	dir := filepath.Join(root, "sessions")
	files, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, errors.New("cannot list Claude Code sessions")
	}
	var ids []string
	for _, file := range files {
		stem, ok := strings.CutSuffix(file.Name(), ".json")
		pid, err := strconv.Atoi(stem)
		if !ok || err != nil || pid <= 1 || !file.Type().IsRegular() {
			continue
		}
		var m struct {
			SessionID string `json:"sessionId"`
			PID       int    `json:"pid"`
			Start     string `json:"procStart"`
		}
		raw, err := os.ReadFile(filepath.Join(dir, file.Name()))
		if err != nil || json.Unmarshal(raw, &m) != nil || m.PID != pid || m.SessionID == "" {
			continue
		}
		process := jobs.ProcessIdentity{PID: pid, StartTime: m.Start}
		if !process.Gone() {
			ids = append(ids, m.SessionID)
		}
	}
	return ids, nil
}
