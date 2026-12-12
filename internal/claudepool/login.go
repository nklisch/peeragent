package claudepool

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/nklisch/peeragent/internal/jobs"
)

var signIn = errors.New("Claude Code needs a fresh login")

func (s Store) moving() bool {
	_, err := os.Lstat(s.Path("moving"))
	return !os.IsNotExist(err)
}

// Claude Code is the only refresher. The page, gateway and import share
// this lock across processes, never holding pool.lock during a CLI call.
func (s Store) withLogin(fn func() error) error {
	if os.MkdirAll(s.Root, 0700) != nil {
		return unavailable
	}
	return jobs.WithFileLock(s.Path("login.lock"), func() error {
		if s.moving() {
			return interrupted
		}
		return fn()
	})
}

// PageIdentity reads only Claude Code's local display fields. Never put
// them into gateway routing, events or the shared status.
func (s Store) PageIdentity(name string) string {
	raw, err := privateRead(filepath.Join(s.ManagedAccountDir(name), ".claude.json"))
	var config struct {
		Account struct{ EmailAddress, DisplayName, Username string } `json:"oauthAccount"`
	}
	if err != nil || json.Unmarshal(raw, &config) != nil {
		return ""
	}
	a := config.Account
	return cmp.Or(a.EmailAddress, a.Username, a.DisplayName)
}

func identity(dir string) string {
	raw, err := privateRead(filepath.Join(dir, ".claude.json"))
	var c cliConfig
	if err != nil || json.Unmarshal(raw, &c) != nil {
		return ""
	}
	return c.Account.UUID
}

func missingLogin(dir string) bool {
	login, err := readLogin(dir)
	return errors.Is(err, os.ErrNotExist) || err == nil && login.Refresh == "" && login.Expires > 0 && login.Expires <= time.Now().UnixMilli()
}

// Re-read after taking the lock. A probe or another turn may already
// have renewed the grant. A rejected token gets one native check.
func (s Store) access(ctx context.Context, name, rejected string) (string, error) {
	dir := s.ManagedAccountDir(name)
	login, err := readLogin(dir)
	if err != nil {
		return "", signIn
	}
	needsRefresh := func() bool {
		return login.Access == rejected || login.Expires > 0 && login.Expires <= time.Now().Add(time.Minute).UnixMilli()
	}
	if !needsRefresh() {
		return login.Access, nil
	}
	err = s.withLogin(func() error {
		login, err = readLogin(dir)
		if err != nil {
			return signIn
		}
		if !needsRefresh() {
			return nil
		}
		_, usageErr := readUsage(ctx, dir)
		login, err = readLogin(dir)
		if err != nil || login.Access == rejected {
			return signIn
		}
		if login.Expires > 0 && login.Expires <= time.Now().UnixMilli() {
			if usageErr != nil && login.Refresh != "" {
				return unavailable
			}
			return signIn
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	return login.Access, nil
}
