package claudepool

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/nklisch/peeragent/internal/accountpool"
	"github.com/nklisch/peeragent/internal/browserprofile"
)

// UsagePageURL is Anthropic's settings usage page, where saved limit resets
// are spent (clau.de/reset redirects here).
const UsagePageURL = "https://claude.ai/new#settings/usage"

// OpenOptions configures opening a Claude account in its dedicated browser
// profile window.
type OpenOptions struct {
	// URL overrides UsagePageURL when non-empty (used by stand-in tests).
	URL string
	// Browser overrides runtime browser discovery when non-empty.
	Browser string
	// ExtraArgs are optional test-only switches appended before URL.
	ExtraArgs []string
}

// OpenTarget describes one Claude account to open in its own browser window.
type OpenTarget struct {
	Name           string
	Identity       string
	ProfileKey     string
	ProfileDir     string
	ProfileCreated bool
	WindowName     string
	SameAs         []string
	Resets         []ResetChoice
	ResetInfo      []SavedReset
}

func (s Store) profileKey(name string) string {
	return profileFor(name, s.identityOf(name))
}

func profileFor(name, sub string) string {
	if sub != "" {
		sum := sha256.Sum256([]byte("claude:" + sub))
		return "sub-" + hex.EncodeToString(sum[:8])
	}
	return "acct-" + name
}

func windowNameFor(name, id string) string {
	if id != "" && id != name {
		return fmt.Sprintf("Claude — %s (%s)", id, name)
	}
	return "Claude — " + name
}

func (s Store) targetFor(cfg accountpool.Config, name string, sameAs []string) (OpenTarget, error) {
	if !valid(name) {
		return OpenTarget{}, errors.New("choose a short label without an email address")
	}
	if !cfg.Has(name) {
		return OpenTarget{}, fmt.Errorf("the Claude account pool has no account named %q", name)
	}
	account, _ := cfg.Find(name)
	key := s.profileKey(name)
	id := s.PageIdentity(name)
	if account.Claude != nil && s.identityOf(name) == "" {
		who := s.expectedLogin(name, account.Claude.Source)
		key = profileFor(name, who.uuid)
		id = cmp.Or(who.email, id)
	}
	dir, err := browserprofile.ProfileDir(general, key)
	if err != nil {
		return OpenTarget{}, err
	}
	if sameAs == nil {
		if sub := identity(s.ManagedAccountDir(name)); sub != "" {
			for _, other := range cfg.Accounts {
				if other.Name != name && identity(s.ManagedAccountDir(other.Name)) == sub {
					sameAs = append(sameAs, other.Name)
				}
			}
		}
	}
	return OpenTarget{
		Name:       name,
		Identity:   id,
		ProfileKey: key,
		ProfileDir: dir,
		WindowName: windowNameFor(name, id),
		SameAs:     sameAs,
	}, nil
}

// ResolveOpenTarget locates the account and its dedicated browser profile
// folder without creating the folder or starting a browser.
func (s Store) ResolveOpenTarget(name string) (OpenTarget, error) {
	cfg, _, err := s.Load()
	if err != nil {
		return OpenTarget{}, err
	}
	return s.targetFor(cfg, name, nil)
}

// ResetOpenPlan returns each unique Claude subscription that holds at least
// one live saved reset, ordered in the accounts page's suggested order. A
// subscription added multiple times (or holding multiple saved resets) appears
// once, at its earliest position in the suggested order.
func (s Store) ResetOpenPlan(now time.Time) (targets []OpenTarget, unchecked []string, err error) {
	cfg, _, err := s.Load()
	if err != nil {
		return nil, nil, err
	}
	v, err := s.Snapshot(now)
	if err != nil {
		return nil, nil, err
	}
	s.AddSavedResets(&v, now)
	if v.Saved == nil {
		return nil, nil, nil
	}
	byName := make(map[string]Account, len(v.Accounts))
	for _, a := range v.Accounts {
		byName[a.Name] = a
	}
	indexBySub := map[string]int{}
	for _, choice := range v.Saved.Order {
		acc, ok := byName[choice.Name]
		if !ok || acc.SavedResets == nil || choice.Reset < 0 || choice.Reset >= len(acc.SavedResets.Resets) {
			continue
		}
		reset := acc.SavedResets.Resets[choice.Reset]
		sub := identity(s.ManagedAccountDir(choice.Name))
		if sub == "" {
			sub = "row " + choice.Name
		}
		if idx, seen := indexBySub[sub]; seen {
			targets[idx].Resets = append(targets[idx].Resets, choice)
			targets[idx].ResetInfo = append(targets[idx].ResetInfo, reset)
			continue
		}
		target, err := s.targetFor(cfg, choice.Name, acc.SameAs)
		if err != nil {
			return nil, nil, err
		}
		target.Resets = []ResetChoice{choice}
		target.ResetInfo = []SavedReset{reset}
		indexBySub[sub] = len(targets)
		targets = append(targets, target)
	}
	return targets, v.Saved.Unchecked, nil
}

// OpenAccount opens claude.ai's usage page in the named account's dedicated
// browser profile window.
func (s Store) OpenAccount(name string, opts OpenOptions) (OpenTarget, *browserprofile.Process, error) {
	target, err := s.ResolveOpenTarget(name)
	if err != nil {
		return OpenTarget{}, nil, err
	}
	return OpenPreparedTarget(target, opts)
}

// OpenPreparedTarget creates the target's private profile folder (if needed)
// and launches an ordinary Chromium-family browser window pointing at the
// usage page.
func OpenPreparedTarget(target OpenTarget, opts OpenOptions) (OpenTarget, *browserprofile.Process, error) {
	browser := opts.Browser
	if browser == "" {
		var err error
		browser, err = browserprofile.FindBrowser()
		if err != nil {
			return OpenTarget{}, nil, err
		}
	}
	dir, created, err := browserprofile.EnsureProfileDir(general, target.ProfileKey)
	if err != nil {
		return OpenTarget{}, nil, err
	}
	target.ProfileDir = dir
	target.ProfileCreated = created
	proc, err := browserprofile.Start(browserprofile.LaunchOptions{
		Browser:    browser,
		ProfileDir: dir,
		WindowName: target.WindowName,
		URL:        cmp.Or(opts.URL, UsagePageURL),
		ExtraArgs:  opts.ExtraArgs,
	})
	if err != nil {
		return OpenTarget{}, nil, err
	}
	return target, proc, nil
}
