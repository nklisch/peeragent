package executil

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

const (
	// ConfigEnvVar overrides the machine config file path, or "off" to disable it.
	ConfigEnvVar = "PEERAGENT_CONFIG"
	// PathPrependEnvVar exposes configured path_prepend entries to launched targets.
	PathPrependEnvVar = "PEERAGENT_PATH_PREPEND"
)

// MachineConfig holds optional machine-level settings from
// <user config dir>/peeragent/config.json. Absent means every setting is off.
type MachineConfig struct {
	PathPrepend []string `json:"path_prepend,omitempty"`
}

// ConfigPath returns the machine config file path, or disabled=true when
// PEERAGENT_CONFIG=off.
func ConfigPath() (path string, disabled bool, err error) {
	if override := strings.TrimSpace(os.Getenv(ConfigEnvVar)); override != "" {
		if strings.EqualFold(override, "off") {
			return "", true, nil
		}
		return override, false, nil
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", false, fmt.Errorf("locate peeragent config directory: %w", err)
	}
	return filepath.Join(dir, "peeragent", "config.json"), false, nil
}

// LoadMachineConfig reads and validates the optional machine config file.
// A missing file returns an empty config with no error so other users stay untouched.
func LoadMachineConfig() (MachineConfig, error) {
	path, disabled, err := ConfigPath()
	if err != nil || disabled {
		return MachineConfig{}, err
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return MachineConfig{}, nil
	}
	if err != nil {
		return MachineConfig{}, fmt.Errorf("read %s: %w (set %s=off to bypass)", path, err, ConfigEnvVar)
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return MachineConfig{}, fmt.Errorf("invalid %s: empty JSON file (set %s=off to bypass)", path, ConfigEnvVar)
	}
	var cfg MachineConfig
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cfg); err != nil {
		return MachineConfig{}, fmt.Errorf("invalid %s: %w (set %s=off to bypass)", path, err, ConfigEnvVar)
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return MachineConfig{}, fmt.Errorf("invalid %s: unexpected trailing content (set %s=off to bypass)", path, ConfigEnvVar)
	}
	cleaned := make([]string, 0, len(cfg.PathPrepend))
	seen := make(map[string]bool, len(cfg.PathPrepend))
	for i, raw := range cfg.PathPrepend {
		dir := strings.TrimSpace(raw)
		if dir == "" {
			return MachineConfig{}, fmt.Errorf("invalid %s: path_prepend[%d] is empty (set %s=off to bypass)", path, i, ConfigEnvVar)
		}
		if strings.ContainsAny(dir, "\x00\r\n") || strings.ContainsRune(dir, os.PathListSeparator) {
			return MachineConfig{}, fmt.Errorf("invalid %s: path_prepend[%d] %q contains a disallowed separator or control character (set %s=off to bypass)", path, i, raw, ConfigEnvVar)
		}
		if !filepath.IsAbs(dir) {
			return MachineConfig{}, fmt.Errorf("invalid %s: path_prepend[%d] %q must be an absolute path (set %s=off to bypass)", path, i, raw, ConfigEnvVar)
		}
		dir = filepath.Clean(dir)
		key := dir
		if runtime.GOOS == "windows" {
			key = strings.ToLower(dir)
		}
		if !seen[key] {
			seen[key] = true
			cleaned = append(cleaned, dir)
		}
	}
	cfg.PathPrepend = cleaned
	return cfg, nil
}

type pathPrependKey struct{}

// WithPathPrepend attaches directories to prepend to PATH for every target
// process started with ctx.
func WithPathPrepend(ctx context.Context, dirs []string) context.Context {
	if len(dirs) == 0 {
		return ctx
	}
	copied := append([]string(nil), dirs...)
	return context.WithValue(ctx, pathPrependKey{}, copied)
}

// PathPrepend returns the directories attached to ctx to prepend to PATH.
func PathPrepend(ctx context.Context) []string {
	if ctx == nil {
		return nil
	}
	dirs, _ := ctx.Value(pathPrependKey{}).([]string)
	if len(dirs) == 0 {
		return nil
	}
	return append([]string(nil), dirs...)
}

func prependPathEnvironment(ctx context.Context, env []string) []string {
	dirs := PathPrepend(ctx)
	if len(dirs) == 0 {
		return env
	}
	return applyPathPrepend(env, dirs)
}

func applyPathPrepend(env []string, dirs []string) []string {
	if len(dirs) == 0 {
		return env
	}
	normKey := func(k string) string {
		if runtime.GOOS == "windows" {
			return strings.ToUpper(k)
		}
		return k
	}
	normDir := func(d string) string {
		cleaned := filepath.Clean(d)
		if runtime.GOOS == "windows" {
			return strings.ToLower(cleaned)
		}
		return cleaned
	}
	pathKey := "PATH"
	existingPath := ""
	foundPath := false
	out := make([]string, 0, len(env)+2)
	for _, entry := range env {
		key, val, hasEq := strings.Cut(entry, "=")
		if !hasEq {
			out = append(out, entry)
			continue
		}
		nk := normKey(key)
		if nk == "PATH" {
			pathKey = key
			existingPath = val
			foundPath = true
			continue
		}
		if nk == PathPrependEnvVar {
			continue
		}
		out = append(out, entry)
	}
	prepended := make(map[string]bool, len(dirs))
	merged := make([]string, 0, len(dirs)+8)
	for _, d := range dirs {
		k := normDir(d)
		if !prepended[k] {
			prepended[k] = true
			merged = append(merged, d)
		}
	}
	if foundPath && existingPath != "" {
		for _, entry := range filepath.SplitList(existingPath) {
			if entry != "" && prepended[normDir(entry)] {
				continue
			}
			merged = append(merged, entry)
		}
	}
	sep := string(os.PathListSeparator)
	out = append(out, pathKey+"="+strings.Join(merged, sep), PathPrependEnvVar+"="+strings.Join(dirs, sep))
	return out
}
