package jobs

import (
	"bufio"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// gitCheckout holds the paths Git's rev-parse reports for a live checkout.
type gitCheckout struct {
	gitDir    string
	top       string
	commonDir string
}

// discoverGitCheckout resolves Git's git-dir, toplevel, and git-common-dir
// directly from .git metadata without spawning a git subprocess. Unusual
// environments (GIT_* overrides, bare repositories, symlinked .git entries,
// or non-standard layouts) fall back to git rev-parse.
func discoverGitCheckout(cwd string) (gitCheckout, bool) {
	if os.Getenv("GIT_DIR") != "" || os.Getenv("GIT_WORK_TREE") != "" || os.Getenv("GIT_COMMON_DIR") != "" || os.Getenv("GIT_CEILING_DIRECTORIES") != "" {
		return discoverGitCheckoutExec(cwd)
	}
	abs, err := filepath.Abs(cwd)
	if err != nil {
		return discoverGitCheckoutExec(cwd)
	}
	canon, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return discoverGitCheckoutExec(cwd)
	}
	dir := canon
	for {
		dotGit := filepath.Join(dir, ".git")
		fi, err := os.Lstat(dotGit)
		if err == nil {
			if fi.Mode()&os.ModeSymlink != 0 {
				return discoverGitCheckoutExec(cwd)
			}
			if fi.IsDir() {
				if !looksLikeGitDir(dotGit) {
					return discoverGitCheckoutExec(cwd)
				}
				commonDir, ok := resolveCommonDir(dotGit)
				if !ok {
					return discoverGitCheckoutExec(cwd)
				}
				return gitCheckout{gitDir: dotGit, top: dir, commonDir: commonDir}, true
			}
			if fi.Mode().IsRegular() {
				target, ok := readGitDirPointer(dotGit, dir)
				if !ok || !looksLikeGitDir(target) {
					return discoverGitCheckoutExec(cwd)
				}
				commonDir, ok := resolveCommonDir(target)
				if !ok {
					return discoverGitCheckoutExec(cwd)
				}
				return gitCheckout{gitDir: target, top: dir, commonDir: commonDir}, true
			}
			return discoverGitCheckoutExec(cwd)
		}
		if !os.IsNotExist(err) {
			return discoverGitCheckoutExec(cwd)
		}
		// Inside a bare repository or inside a .git directory itself: defer to git.
		if looksLikeGitDir(dir) {
			return discoverGitCheckoutExec(cwd)
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return gitCheckout{}, false
		}
		dir = parent
	}
}

func discoverGitCheckoutExec(cwd string) (gitCheckout, bool) {
	out, _ := exec.Command("git", "-C", cwd, "rev-parse", "--absolute-git-dir", "--show-toplevel", "--path-format=absolute", "--git-common-dir").Output()
	gitDir, rest, _ := strings.Cut(strings.TrimSpace(string(out)), "\n")
	top, common, _ := strings.Cut(rest, "\n")
	gitDir = strings.TrimSpace(gitDir)
	if !filepath.IsAbs(gitDir) {
		return gitCheckout{}, false
	}
	return gitCheckout{
		gitDir:    gitDir,
		top:       strings.TrimSpace(top),
		commonDir: strings.TrimSpace(common),
	}, true
}

func looksLikeGitDir(dir string) bool {
	if fi, err := os.Stat(filepath.Join(dir, "HEAD")); err != nil || fi.IsDir() {
		return false
	}
	if _, err := os.Stat(filepath.Join(dir, "commondir")); err == nil {
		return true
	}
	if fi, err := os.Stat(filepath.Join(dir, "objects")); err == nil && fi.IsDir() {
		return true
	}
	return false
}

func readGitDirPointer(dotGitFile, baseDir string) (string, bool) {
	data, err := os.ReadFile(dotGitFile)
	if err != nil {
		return "", false
	}
	line := strings.TrimSpace(string(data))
	if !strings.HasPrefix(line, "gitdir:") {
		return "", false
	}
	target := strings.TrimSpace(strings.TrimPrefix(line, "gitdir:"))
	if target == "" {
		return "", false
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(baseDir, target)
	}
	target = filepath.Clean(target)
	if resolved, err := filepath.EvalSymlinks(target); err == nil {
		target = resolved
	}
	return target, true
}

func resolveCommonDir(gitDir string) (string, bool) {
	data, err := os.ReadFile(filepath.Join(gitDir, "commondir"))
	if os.IsNotExist(err) {
		return gitDir, true
	}
	if err != nil {
		return "", false
	}
	target := strings.TrimSpace(string(data))
	if target == "" {
		return "", false
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(gitDir, target)
	}
	target = filepath.Clean(target)
	if resolved, err := filepath.EvalSymlinks(target); err == nil {
		target = resolved
	}
	return target, true
}

// HeadCommit returns the checkout's HEAD commit hash, or "" if the store is not
// a live Git checkout or has no resolvable HEAD. Reads .git/HEAD and loose or
// packed refs directly without spawning git for standard repositories.
func (s Store) HeadCommit(ctx context.Context, cwd string) string {
	if s.gitDir == "" {
		return ""
	}
	if oid, ok := readHeadCommitDirect(s.gitDir, s.commonDir); ok {
		return oid
	}
	out, err := exec.CommandContext(ctx, "git", "-C", cwd, "rev-parse", "--verify", "HEAD").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func readHeadCommitDirect(gitDir, commonDir string) (string, bool) {
	data, err := os.ReadFile(filepath.Join(gitDir, "HEAD"))
	if err != nil {
		return "", false
	}
	head := strings.TrimSpace(string(data))
	if isGitOID(head) {
		return head, true
	}
	if !strings.HasPrefix(head, "ref:") {
		return "", false
	}
	ref := strings.TrimSpace(strings.TrimPrefix(head, "ref:"))
	if ref == "" {
		return "", false
	}
	refRel := filepath.FromSlash(ref)
	for _, base := range []string{gitDir, commonDir} {
		if base == "" {
			continue
		}
		refData, err := os.ReadFile(filepath.Join(base, refRel))
		if err == nil {
			oid := strings.TrimSpace(string(refData))
			if isGitOID(oid) {
				return oid, true
			}
			// Symbolic ref chain or unexpected format: fall back to git.
			return "", false
		}
	}
	packedBase := commonDir
	if packedBase == "" {
		packedBase = gitDir
	}
	if oid, ok := readPackedRef(filepath.Join(packedBase, "packed-refs"), ref); ok {
		return oid, true
	}
	return "", false
}

func readPackedRef(path, ref string) (string, bool) {
	f, err := os.Open(path)
	if err != nil {
		return "", false
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" || line[0] == '#' || line[0] == '^' {
			continue
		}
		oid, name, ok := strings.Cut(line, " ")
		if ok && name == ref && isGitOID(oid) {
			return oid, true
		}
	}
	return "", false
}

func isGitOID(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}
