package app

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// ErrFollowerUpgrade is returned by Follow when a newer peeragent binary is
// installed at the follower's stable launcher path so the caller can re-exec
// cleanly in place without holding a claim or losing a wake.
var ErrFollowerUpgrade = errors.New("newer peeragent release installed")

// FollowerExecutable returns the stable path a follower service should execute
// and watch for upgrades. When argv0 traverses a symlink (such as
// .../current/peeragent) to the running executable, or when the executable
// sits in .../releases/<rev>/<name> beside .../current/<name>, that stable
// path is returned so restarts and in-place re-execs take each new release.
func FollowerExecutable(argv0, executable string) string {
	executable = filepath.Clean(executable)
	exeInfo, exeErr := os.Stat(executable)
	if candidate := resolveArgv0(argv0); candidate != "" && candidate != executable {
		if info, err := os.Stat(candidate); err == nil && exeErr == nil && os.SameFile(info, exeInfo) {
			return candidate
		}
	}
	base := filepath.Base(executable)
	revDir := filepath.Dir(executable)
	releasesDir := filepath.Dir(revDir)
	if filepath.Base(releasesDir) == "releases" {
		current := filepath.Join(filepath.Dir(releasesDir), "current", base)
		if info, err := os.Stat(current); err == nil && info.Mode().IsRegular() && info.Mode()&0o111 != 0 {
			return current
		}
	}
	return executable
}

func resolveArgv0(argv0 string) string {
	argv0 = strings.TrimSpace(argv0)
	if argv0 == "" {
		return ""
	}
	if filepath.IsAbs(argv0) {
		return filepath.Clean(argv0)
	}
	if strings.ContainsRune(argv0, os.PathSeparator) {
		abs, err := filepath.Abs(argv0)
		if err != nil {
			return ""
		}
		return filepath.Clean(abs)
	}
	found, err := exec.LookPath(argv0)
	if err != nil {
		return ""
	}
	abs, err := filepath.Abs(found)
	if err != nil {
		return ""
	}
	return filepath.Clean(abs)
}

// FollowerUpgrade watches the follower's stable launcher path for a newer
// installed binary than the one running in this process.
type FollowerUpgrade struct {
	stablePath  string
	runningInfo os.FileInfo
}

// NewFollowerUpgrade captures the running binary's identity and stable path at
// startup. Returns nil when the running binary cannot be inspected.
func NewFollowerUpgrade(argv0 string) *FollowerUpgrade {
	runningPath, err := os.Executable()
	if err != nil {
		return nil
	}
	return newFollowerUpgradeFor(argv0, runningPath)
}

func newFollowerUpgradeFor(argv0, runningPath string) *FollowerUpgrade {
	runningInfo, err := os.Stat(runningPath)
	if err != nil {
		return nil
	}
	stablePath := FollowerExecutable(argv0, runningPath)
	if stablePath == "" {
		return nil
	}
	return &FollowerUpgrade{
		stablePath:  stablePath,
		runningInfo: runningInfo,
	}
}

// Target reports the stable executable path when it now resolves to a regular
// executable file distinct from the one this process started with.
func (u *FollowerUpgrade) Target() (string, bool) {
	if u == nil || u.stablePath == "" || u.runningInfo == nil {
		return "", false
	}
	info, err := os.Stat(u.stablePath)
	if err != nil || !info.Mode().IsRegular() || info.Mode()&0o111 == 0 {
		return "", false
	}
	if os.SameFile(u.runningInfo, info) {
		return "", false
	}
	resolved, err := filepath.EvalSymlinks(u.stablePath)
	if err != nil || resolved == "" {
		return "", false
	}
	return u.stablePath, true
}

// Needed reports whether a newer release is installed at the stable path.
func (u *FollowerUpgrade) Needed() bool {
	_, ok := u.Target()
	return ok
}

// Reexec replaces the current process image with the newer binary at the
// stable path, preserving argv[0] as the stable path so future releases chain.
func (u *FollowerUpgrade) Reexec(args, env []string) error {
	target, ok := u.Target()
	if !ok {
		return nil
	}
	argv := make([]string, max(1, len(args)))
	argv[0] = target
	if len(args) > 1 {
		copy(argv[1:], args[1:])
	}
	return execSelf(target, argv, env)
}
