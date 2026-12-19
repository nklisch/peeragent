package jobs

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

// RepoScope is a repository's membership for a listing: its live checkouts
// (main and linked worktrees, read from Git's own files without spawning Git)
// and the linked checkouts recorded before they were removed.
type RepoScope struct {
	CommonDir string   `json:"common_dir"`
	Live      []string `json:"live"`
	Removed   []string `json:"removed"`
	// Unchecked are recorded checkouts whose existence could not be read:
	// an access error proves no removal.
	Unchecked []string `json:"unchecked,omitempty"`
}

// ResolveRepo resolves dir's repository once.
func ResolveRepo(dir string) (RepoScope, bool, error) {
	checkout, ok := discoverGitCheckout(dir)
	if !ok || checkout.commonDir == "" {
		return RepoScope{}, false, nil
	}
	common := filepath.Clean(checkout.commonDir)
	scope := RepoScope{CommonDir: common}
	live := map[string]bool{}
	if filepath.Base(common) == ".git" {
		live[filepath.Dir(common)] = true
	}
	if checkout.top != "" {
		live[filepath.Clean(checkout.top)] = true
	}
	if entries, err := os.ReadDir(filepath.Join(common, "worktrees")); err == nil {
		for _, e := range entries {
			data, err := os.ReadFile(filepath.Join(common, "worktrees", e.Name(), "gitdir"))
			if err != nil {
				continue
			}
			p := strings.TrimSpace(string(data))
			if !filepath.IsAbs(p) {
				continue
			}
			top := filepath.Dir(filepath.Clean(p))
			if _, err := os.Stat(top); err == nil {
				live[top] = true
			}
		}
	}
	recorded, err := linkedCheckouts(common)
	if err != nil {
		return scope, true, err
	}
	seen := map[string]bool{}
	for _, dir := range recorded {
		if live[dir] || seen[dir] {
			continue
		}
		seen[dir] = true
		// Existence is checked once per distinct linked path.
		_, err := os.Stat(dir)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			scope.Removed = append(scope.Removed, dir)
		case err != nil:
			scope.Unchecked = append(scope.Unchecked, dir)
		default:
			// Exists but Git no longer lists it: a live sibling no longer
			// linked; its jobs still belong to the repository.
			live[dir] = true
		}
	}
	for dir := range live {
		scope.Live = append(scope.Live, dir)
	}
	sort.Strings(scope.Live)
	sort.Strings(scope.Removed)
	return scope, true, nil
}

// linkedCheckouts reads the recorded worktree links of a repository.
func linkedCheckouts(commonDir string) ([]string, error) {
	root, err := recordsRoot()
	if err != nil {
		return nil, nil
	}
	dir := filepath.Join(root, "worktrees", checkoutKey(commonDir))
	var out []string
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		if !e.Type().IsRegular() || !indexFileName(e.Name()) {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			continue
		}
		p := string(data)
		if filepath.IsAbs(p) && checkoutKey(p) == e.Name() {
			out = append(out, p)
		}
	}
	return out, nil
}

// StoreRoots are the physical job folders a checkout's jobs can live in:
// durable records, Git-admin and local stores.
func StoreRoots(checkout string) []string {
	st := NewStore(checkout)
	var out []string
	for _, r := range st.roots() {
		if r != "" {
			out = append(out, r)
		}
	}
	return out
}

// ResolveRepoTop is the checkout top of a directory inside Git.
func ResolveRepoTop(dir string) (string, bool, error) {
	if _, err := os.Stat(dir); err != nil {
		return "", false, nil
	}
	sc := resolveScope(dir)
	return sc.checkout, sc.repo != "", nil
}

// scopeCache resolves a CWD's checkout and repository (Git common directory)
// once per process.
var scopeCache sync.Map

type cwdScope struct{ checkout, repo string }

func resolveScope(cwd string) cwdScope {
	if v, ok := scopeCache.Load(cwd); ok {
		return v.(cwdScope)
	}
	sc := cwdScope{checkout: filepath.Clean(cwd)}
	if checkout, ok := discoverGitCheckout(cwd); ok {
		if checkout.top != "" && filepath.IsAbs(checkout.top) {
			sc.checkout = filepath.Clean(checkout.top)
		}
		sc.repo = filepath.Clean(checkout.commonDir)
	}
	scopeCache.Store(cwd, sc)
	return sc
}
