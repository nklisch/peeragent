package claudepool

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSignInUsesSavedSubscription(t *testing.T) {
	f := active(t)
	t.Setenv("PEERAGENT_STATE_DIR", f.home)
	must(t, writeRecord(filepath.Join(f.source, "config.json"), map[string]any{"profiles": []map[string]string{
		{"id": "p0", "name": "saved@example.test", "kind": "oauth", "account_uuid": "original"},
	}}))
	v := f.view(t)
	if got := f.PageIdentities(v.Accounts)["blue"]; got != "saved@example.test" {
		t.Fatal(got)
	}
	target, err := f.ResolveOpenTarget("blue")
	must(t, err)
	if target.ProfileKey != profileFor("blue", "original") {
		t.Fatal("reset profile changed on logout")
	}
	f.cli(t, "")
	fake := `#!/bin/sh
set -eu
case "$*" in
"auth login --claudeai --email saved@example.test")
 test -n "$BROWSER"
 test "$PEERAGENT_CLAUDE_LOGIN_PROFILE" = "` + target.ProfileKey + `"
 echo '{"oauthAccount":{"emailAddress":"other@example.test","accountUuid":"wrong"}}' >.claude.json;;
"auth logout") echo '{}' > .claude.json;;
*stream-json*) read -r line; echo '` + reply + `';;
*) exit 1;;
esac
`
	login := func(script string) error {
		must(t, os.WriteFile(filepath.Join(f.home, "claude"), []byte(script), 0700))
		return f.Login(context.Background(), "blue", false)
	}
	if err := login(fake); err == nil || !strings.Contains(err.Error(), "wrong Claude account") || f.identityOf("blue") != "" {
		t.Fatal("mismatched login not signed out", err)
	}
	if f.view(t).Accounts[0].SignIn != "needs_sign_in" {
		t.Fatal("mismatched account eligible")
	}
	correct := strings.NewReplacer("other@example.test", "saved@example.test", "wrong", "original").Replace(fake)
	must(t, login(correct))
	if a := f.view(t).Accounts[0]; a.SignIn != "signed_in" || f.profileKey("blue") != target.ProfileKey {
		t.Fatal("lost account after sign-in")
	}
}

func TestLoginBrowserRejectsForeignURL(t *testing.T) {
	t.Setenv(loginProfileEnv, "acct-blue")
	if handled, err := LoginBrowser([]string{"https://example.org/oauth/authorize"}); !handled || err == nil {
		t.Fatal("unexpected browser target")
	}
}
