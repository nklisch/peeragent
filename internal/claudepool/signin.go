package claudepool

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/nklisch/peeragent/internal/accountpool"
	"github.com/nklisch/peeragent/internal/browserprofile"
)

// Imported rows can lose all local identity fields on logout. Keep the
// saved subscription distinct from whichever browser login was last used.
type signInIdentity struct{ email, uuid string }

func importedIdentities() map[string]signInIdentity {
	dir, err := sourceDir()
	if err != nil {
		return nil
	}
	raw, err := privateRead(filepath.Join(dir, "config.json"))
	var pool struct{ Profiles []profile }
	if err != nil || json.Unmarshal(raw, &pool) != nil {
		return nil
	}
	out := map[string]signInIdentity{}
	for _, p := range pool.Profiles {
		if p.ID == "" || p.Kind != "" && p.Kind != "oauth" {
			continue
		}
		who := signInIdentity{uuid: p.UUID}
		if strings.Contains(p.Name, "@") {
			who.email = p.Name
		}
		out[digest(p.ID)] = who
	}
	return out
}

// PageIdentities is private to the authenticated accounts page.
func (s Store) PageIdentities(accounts []Account) map[string]string {
	saved := importedIdentities()
	out := map[string]string{}
	for _, a := range accounts {
		name := s.PageIdentity(a.Name)
		if expected := saved[a.source].email; expected != "" && (name == "" || a.SignIn == "needs_sign_in") {
			name = expected
		}
		out[a.Name] = name
	}
	return out
}

func (s Store) expectedLogin(name, source string) signInIdentity {
	var who signInIdentity
	if source != "" {
		who = importedIdentities()[source]
	}
	if who.uuid == "" {
		who.uuid = s.identityOf(name)
	}
	if who.email == "" {
		if current := s.PageIdentity(name); strings.Contains(current, "@") {
			who.email = current
		}
	}
	return who
}

// Claude Code invokes BROWSER with the complete authorization URL. Its
// printed fallback can be shortened. Let the CLI own the callback and send
// the URL directly to the same profile launcher used for saved resets.
const loginProfileEnv = "PEERAGENT_CLAUDE_LOGIN_PROFILE"

func (s Store) browserLogin(ctx context.Context, name string, who signInIdentity) error {
	self, err := os.Executable()
	if err != nil {
		return errors.New("cannot locate the Claude sign-in browser helper")
	}
	args := []string{"auth", "login", "--claudeai"}
	if who.email != "" {
		args = append(args, "--email", who.email)
	}
	cmd := command(ctx, s.ManagedAccountDir(name), args...)
	cmd.Env = append(cmd.Env, "BROWSER="+self, loginProfileEnv+"="+profileFor(name, who.uuid),
		"PEERAGENT_CLAUDE_LOGIN_WINDOW="+windowNameFor(name, who.email))
	for _, k := range []string{browserprofile.EnvBrowser, "PEERAGENT_STATE_DIR", "XDG_CACHE_HOME", "XAUTHORITY", "XDG_CURRENT_DESKTOP", "XDG_SESSION_TYPE"} {
		if val := os.Getenv(k); val != "" {
			cmd.Env = append(cmd.Env, k+"="+val)
		}
	}
	if cmd.Run() != nil {
		return errors.New("Claude Code sign-in did not finish on this machine")
	}
	if who.uuid != "" && s.identityOf(name) != who.uuid || who.email != "" && !strings.EqualFold(s.PageIdentity(name), who.email) {
		// A browser may have selected another subscription. Prevent its
		// credentials and usage from taking over this saved account.
		now := time.Now().UTC()
		if err := s.Update(now, func(_ *accountpool.Config, st *accountpool.State) ([]accountpool.Event, error) {
			a := st.Account(name)
			a.NeedsSignIn = now
			st.Accounts[name] = a
			return nil, nil
		}); err != nil {
			return err
		}
		if command(ctx, s.ManagedAccountDir(name), "auth", "logout").Run() != nil {
			return errors.New("wrong Claude account selected and logout failed. This row needs the saved sign-in")
		}
		return errors.New("wrong Claude account selected. Signed it out. Use the saved email on this row")
	}
	return nil
}

// LoginBrowser handles only the browser invocation of this executable.
// No authorization URL is returned to the page or copied to a log.
func LoginBrowser(args []string) (handled bool, err error) {
	key := os.Getenv(loginProfileEnv)
	if key == "" {
		return false, nil
	}
	if len(args) != 1 {
		return true, invalidStore
	}
	u, err := url.Parse(args[0])
	if err != nil || u.Scheme != "https" || u.User != nil ||
		!(u.Host == "claude.com" && u.Path == "/cai/oauth/authorize" || u.Host == "claude.ai" && u.Path == "/oauth/authorize") {
		return true, invalidStore
	}
	target := OpenTarget{ProfileKey: key, WindowName: os.Getenv("PEERAGENT_CLAUDE_LOGIN_WINDOW")}
	// The browser may spawn other programs that use peeragent normally.
	os.Unsetenv(loginProfileEnv)
	os.Unsetenv("PEERAGENT_CLAUDE_LOGIN_WINDOW")
	os.Unsetenv("BROWSER")
	_, proc, err := OpenPreparedTarget(target, OpenOptions{URL: args[0]})
	if err == nil {
		proc.Detach()
	}
	return true, err
}
