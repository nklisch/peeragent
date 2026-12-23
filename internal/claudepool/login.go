package claudepool

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/nklisch/peeragent/internal/accountpool"
)

var (
	signIn    = errors.New("Claude Code needs a fresh login")
	localBusy = errors.New("Claude account is busy with another local operation")
)

// nativeLease bounds one Claude CLI usage read or token renewal on an account.
const nativeLease = 45 * time.Second

func (s Store) moving() bool {
	_, err := os.Lstat(s.Path("moving"))
	return !os.IsNotExist(err)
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

// clearedLogin reports the file Claude Code leaves when the provider refuses
// a refresh: still present, with both tokens blank.
func clearedLogin(dir string) bool {
	raw, err := privateRead(filepath.Join(dir, credentials))
	var c cliLogin
	return err == nil && json.Unmarshal(raw, &c) == nil && c.OAuth.Access == "" && c.OAuth.Refresh == ""
}

func missingLogin(dir string) bool {
	if clearedLogin(dir) {
		return true
	}
	login, err := readLogin(dir)
	return errors.Is(err, os.ErrNotExist) || err == nil && login.Refresh == "" && login.Expires > 0 && login.Expires <= time.Now().UnixMilli()
}

// Re-read after taking the per-account reservation. A probe or another turn on
// the same account may already have renewed the grant, while operations on
// other accounts proceed without waiting on each other.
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
	waitDeadline := time.Now().Add(15 * time.Second)
	var res accountpool.Reservation
	for {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		var probing time.Time
		now := time.Now().UTC()
		err = s.Update(now, func(cfg *accountpool.Config, st *accountpool.State) ([]accountpool.Event, error) {
			if s.moving() {
				return nil, interrupted
			}
			if !cfg.Has(name) {
				return nil, signIn
			}
			account := st.Account(name)
			if probing = account.Probing(now); !probing.IsZero() {
				return nil, nil
			}
			*st, res = accountpool.ReserveProbe(*st, name, now.Add(nativeLease))
			return nil, nil
		})
		if err != nil {
			return "", err
		}
		if !res.IsZero() {
			break
		}
		login, err = readLogin(dir)
		if err == nil && !needsRefresh() {
			return login.Access, nil
		}
		if time.Now().After(waitDeadline) {
			return "", localBusy
		}
		delay := min(100*time.Millisecond, max(time.Until(probing), time.Millisecond))
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return "", ctx.Err()
		case <-timer.C:
		}
	}
	defer func() { _ = s.ReleaseReservation(res) }()

	login, err = readLogin(dir)
	if err != nil {
		return "", signIn
	}
	if !needsRefresh() {
		return login.Access, nil
	}
	_, usageErr := readUsage(ctx, dir)
	login, err = readLogin(dir)
	if err != nil || login.Access == rejected {
		return "", signIn
	}
	if login.Expires > 0 && login.Expires <= time.Now().UnixMilli() {
		if usageErr != nil && login.Refresh != "" {
			return "", unavailable
		}
		return "", signIn
	}
	return login.Access, nil
}
