package claudepool

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nklisch/peeragent/internal/accountpool"
	"github.com/nklisch/peeragent/internal/jobs"
)

const (
	address     = "127.0.0.1:4317"
	credentials = ".credentials.json"
	deleted     = "\x00claude-unlimited:deleted\x00"
)

var (
	busy         = errors.New("stop claude-unlimited and the Claude gateway before moving logins")
	invalidStore = errors.New("cannot verify the local Claude subscription store")
	conflict     = errors.New("Claude login move refused: conflicting folder, label or saved login")
	interrupted  = errors.New("login move incomplete: keep both services stopped and repeat the move")
)

// Only the Linux disk format is supported. Do not fall back to a possibly
// older keyring grant or import API keys, Codex homes or profile metadata.
type profile struct {
	ID         string
	Name       string
	Kind       string
	Priority   *int
	Enabled    *bool
	Automatic  bool
	Short      *float64 `json:"switch_threshold"`
	Weekly     *float64 `json:"weekly_switch_threshold"`
	CheckShort *bool    `json:"check_five_hour_limit"`
	Subagents  bool     `json:"forced_for_subagents"`
	UUID       string   `json:"account_uuid"`
	Plan       string
}

type savedLogin struct {
	Access  string `json:"access_token"`
	Refresh string `json:"refresh_token"`
	Expires int64  `json:"expires_at"`
}

type cliLogin struct {
	OAuth struct {
		Access  string   `json:"accessToken"`
		Refresh string   `json:"refreshToken"`
		Expires int64    `json:"expiresAt"`
		Scopes  []string `json:"scopes"`
		Plan    string   `json:"subscriptionType,omitempty"`
	} `json:"claudeAiOauth"`
}

type cliConfig struct {
	Account struct {
		UUID string `json:"accountUuid"`
	} `json:"oauthAccount"`
}

func (c cliLogin) saved() savedLogin {
	return savedLogin{c.OAuth.Access, c.OAuth.Refresh, c.OAuth.Expires}
}

func (l savedLogin) native(plan string) cliLogin {
	var c cliLogin
	c.OAuth.Access, c.OAuth.Refresh, c.OAuth.Expires = l.Access, l.Refresh, l.Expires
	c.OAuth.Scopes = strings.Fields("user:profile user:inference user:sessions:claude_code user:mcp_servers user:file_upload")
	if plan == "max" || plan == "pro" {
		c.OAuth.Plan = plan
	}
	return c
}

func digest(id string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(id))) }

func (p profile) account() (accountpool.Account, error) {
	source := digest(p.ID)
	name := p.Name
	// The source sometimes defaults its label to a billing email.
	if !valid(name) {
		name = "claude-" + source[:12]
	}
	a := accountpool.Account{Name: name, Enabled: p.Enabled == nil || *p.Enabled, Automatic: p.Automatic, Priority: 1,
		Claude: &accountpool.ClaudeOptions{Source: source, Subagents: p.Subagents, SkipShort: p.CheckShort != nil && !*p.CheckShort}}
	if p.Priority != nil {
		a.Priority = *p.Priority
	}
	short, week := 98, 98
	for _, n := range []*float64{p.Short, p.Weekly} {
		if n != nil && (*n < 0 || *n > 100) {
			return a, invalidStore
		}
	}
	if p.Short != nil {
		short = int(math.Floor(*p.Short))
		week = short
	}
	if p.Weekly != nil {
		week = int(math.Floor(*p.Weekly))
	}
	a.Thresholds = &accountpool.Thresholds{Stop5h: &short, StopWeekly: &week}
	return a, nil
}

func sourceDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil || runtime.GOOS != "linux" {
		return "", errors.New("Claude gateway requires a Linux home directory")
	}
	return filepath.Join(home, ".claude-unlimited"), nil
}

func plainDir(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.IsDir()
}

// Never propagate file names, parser errors, command output or record bytes.
func privateRead(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return nil, os.ErrNotExist
	}
	if err != nil || !info.Mode().IsRegular() || info.Size() > 4<<20 {
		return nil, invalidStore
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, invalidStore
	}
	return b, nil
}

func privateWrite(path string, data []byte) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".pending-")
	if err != nil {
		return interrupted
	}
	defer os.Remove(f.Name())
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil || closeErr != nil || os.Rename(f.Name(), path) != nil {
		return interrupted
	}
	return syncDir(dir)
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return interrupted
	}
	defer d.Close()
	if d.Sync() != nil {
		return interrupted
	}
	return nil
}

func writeRecord(path string, record any) error {
	data, err := json.Marshal(record)
	if err != nil {
		return interrupted
	}
	return privateWrite(path, data)
}

func readLogin(dir string) (savedLogin, error) {
	raw, err := privateRead(filepath.Join(dir, credentials))
	if err != nil {
		return savedLogin{}, err
	}
	var c cliLogin
	if json.Unmarshal(raw, &c) != nil || c.OAuth.Access == "" {
		return savedLogin{}, invalidStore
	}
	return c.saved(), nil
}

func (s Store) Import(ctx context.Context) error  { return s.transfer(ctx, address, false) }
func (s Store) Restore(ctx context.Context) error { return s.transfer(ctx, address, true) }

// Reserve the actual socket for the entire operation. A PID file catches a
// daemon on a nonstandard port, including one shutting down its listener.
func (s Store) transfer(ctx context.Context, addr string, back bool) error {
	source, err := sourceDir()
	if err != nil {
		return err
	}
	ln, err := net.Listen("tcp4", addr)
	if err != nil {
		return busy
	}
	defer ln.Close()
	raw, err := privateRead(filepath.Join(source, "daemon.pid"))
	if err == nil {
		pid, e := strconv.Atoi(strings.TrimSpace(string(raw)))
		if e != nil || pid <= 1 || jobs.ProcessExists(pid) {
			return busy
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return busy
	}
	if !plainDir(source) || !plainDir(filepath.Join(source, "secrets")) {
		return invalidStore
	}
	if os.MkdirAll(s.Root, 0700) != nil || !plainDir(s.Root) || os.MkdirAll(s.Path("accounts"), 0700) != nil || !plainDir(s.Path("accounts")) {
		return conflict
	}
	err = jobs.WithFileLock(s.Path("login.lock"), func() error {
		return s.move(ctx, source, back)
	})
	if err == nil || err == busy || err == invalidStore || err == conflict {
		return err
	}
	return interrupted
}

type loginMove struct {
	profile                  profile
	account                  accountpool.Account
	dir, source              string
	login                    savedLogin
	owned, native, tombstone bool
}

func (m *loginMove) check(cfg accountpool.Config, back bool) error {
	if acc, ok := cfg.Find(m.account.Name); ok {
		if acc.Claude == nil || acc.Claude.Source != m.account.Claude.Source {
			return conflict
		}
		m.owned = true
	}
	if _, err := os.Lstat(m.dir); !os.IsNotExist(err) {
		if !plainDir(m.dir) {
			return conflict
		}
		marker, err := privateRead(filepath.Join(m.dir, ".peeragent-source"))
		if err != nil || string(marker) != m.account.Claude.Source {
			return conflict
		}
	} else if m.owned {
		return conflict
	}
	raw, err := privateRead(m.source)
	if err != nil {
		return invalidStore
	}
	m.tombstone = bytes.Equal(raw, []byte(deleted))
	if !m.tombstone && (json.Unmarshal(raw, &m.login) != nil || m.login.Access == "" || m.login.Refresh == "") {
		return invalidStore
	}
	c, err := readLogin(m.dir)
	m.native = err == nil
	if m.native {
		if uuid := identity(m.dir); uuid != "" && m.profile.UUID != "" && uuid != m.profile.UUID {
			return conflict
		}
		if c.Refresh == "" || !m.tombstone && m.login != c {
			return conflict
		}
		m.login = c
	} else if !errors.Is(err, os.ErrNotExist) || m.tombstone {
		return conflict
	}
	if !back && m.owned && !m.tombstone {
		return conflict
	}
	return nil
}

func (s Store) move(ctx context.Context, source string, back bool) error {
	if !back {
		grant, err := privateRead(filepath.Join(source, "placeholder_token"))
		if err != nil || len(bytes.TrimSpace(grant)) == 0 {
			return invalidStore
		}
	}
	raw, err := privateRead(filepath.Join(source, "config.json"))
	var pool struct{ Profiles []profile }
	if err != nil || json.Unmarshal(raw, &pool) != nil {
		return invalidStore
	}
	cfg, _, err := s.Load()
	if err != nil {
		return invalidStore
	}
	var moves []loginMove
	labels, ids, grants := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, p := range pool.Profiles {
		if p.Kind != "" && p.Kind != "oauth" {
			continue
		}
		acc, err := p.account()
		if err != nil || p.ID == "" || ids[p.ID] || labels[acc.Name] {
			return conflict
		}
		ids[p.ID], labels[acc.Name] = true, true
		m := loginMove{profile: p, account: acc, dir: s.ManagedAccountDir(acc.Name), source: filepath.Join(source, "secrets", acc.Claude.Source+".cred")}
		if err := m.check(cfg, back); err != nil {
			return err
		}
		if grants[m.login.Refresh] {
			return conflict
		}
		grants[m.login.Refresh] = true
		moves = append(moves, m)
	}
	if len(moves) == 0 {
		return invalidStore
	}
	for _, a := range cfg.Accounts {
		if a.Claude != nil && !labels[a.Name] {
			return conflict
		}
	}
	// Fence out the page, gateway, and any per-account operations atomically
	// under pool.lock so a transfer stays exclusive across the whole pool.
	// Each step can resume from either representation, or from a matching
	// pair left between a durable destination write and removal of source.
	fenceNow := time.Now().UTC()
	if err := s.Update(fenceNow, func(_ *accountpool.Config, st *accountpool.State) ([]accountpool.Event, error) {
		for _, a := range st.Accounts {
			if !a.Probing(fenceNow).IsZero() {
				return nil, busy
			}
		}
		if privateWrite(s.Path("moving"), []byte("pending")) != nil {
			return nil, interrupted
		}
		return nil, nil
	}); err != nil {
		return err
	}
	for _, m := range moves {
		if ctx.Err() != nil || m.apply(ctx, back) != nil {
			return interrupted
		}
	}
	err = s.Update(time.Now().UTC(), func(c *accountpool.Config, st *accountpool.State) ([]accountpool.Event, error) {
		for _, m := range moves {
			if back {
				c.Accounts = slices.DeleteFunc(c.Accounts, func(a accountpool.Account) bool { return a.Name == m.account.Name })
				delete(st.Accounts, m.account.Name)
			} else if !m.owned {
				c.Accounts = append(c.Accounts, m.account)
			}
		}
		return nil, nil
	})
	if err != nil || os.Remove(s.Path("moving")) != nil {
		return interrupted
	}
	return syncDir(s.Root)
}

func (m loginMove) apply(ctx context.Context, back bool) error {
	file := filepath.Join(m.dir, credentials)
	if back {
		if m.tombstone && writeRecord(m.source, m.login) != nil {
			return interrupted
		}
		if m.native {
			if os.Remove(file) != nil {
				return interrupted
			}
			return syncDir(m.dir)
		}
		return nil
	}
	if !m.native {
		if !plainDir(m.dir) {
			if os.Mkdir(m.dir, 0700) != nil || privateWrite(filepath.Join(m.dir, ".peeragent-source"), []byte(m.account.Claude.Source)) != nil || syncDir(filepath.Dir(m.dir)) != nil {
				return interrupted
			}
		}
		var config cliConfig
		config.Account.UUID = m.profile.UUID
		if writeRecord(filepath.Join(m.dir, ".claude.json"), config) != nil || writeRecord(file, m.login.native(m.profile.Plan)) != nil {
			return interrupted
		}
	}
	if !m.tombstone && privateWrite(m.source, []byte(deleted)) != nil {
		return interrupted
	}
	// The source's deletion marker is authoritative even if the optional
	// Secret Service mirror is absent or locked. Never read that mirror.
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	_ = exec.CommandContext(ctx, "secret-tool", "clear", "service", "claude-unlimited.oauth", "account", m.profile.ID).Run()
	return nil
}
