package jobs

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// olderWriters lists peeragent processes that may write root without the
// mode guard: a running executable lacking ProtocolMarker whose state root is
// root. A process whose image or environment cannot be read counts as
// possibly older. Process images identify a reason to refuse, never a
// process to stop.
func olderWriters(root, assume string) ([]string, error) {
	if assume != "" {
		return nil, nil
	}
	return olderWritersIn("/proc", root)
}

// stateDirFromEnviron returns PEERAGENT_STATE_DIR from a process's
// NUL-separated environment and nothing else: the environment can hold
// tokens, and no other variable is kept, logged or printed. An empty result
// means the variable is unset.
func stateDirFromEnviron(env []byte) string {
	value := ""
	for _, kv := range bytes.Split(env, []byte{0}) {
		if v, ok := bytes.CutPrefix(kv, []byte("PEERAGENT_STATE_DIR=")); ok {
			value = string(v)
		}
	}
	return value
}

func olderWritersIn(procDir, root string) ([]string, error) {
	entries, err := os.ReadDir(procDir)
	if err != nil {
		return nil, fmt.Errorf("cannot inventory processes (%v); pass --assume-no-older-writers REASON", err)
	}
	self := os.Getpid()
	defaultRoot := ""
	if base, err := os.UserCacheDir(); err == nil {
		defaultRoot = filepath.Join(base, "peeragent")
	}
	images := map[string]bool{} // device:inode -> has marker
	var out []string
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid == self {
			continue
		}
		proc := filepath.Join(procDir, e.Name())
		exe, err := os.Readlink(filepath.Join(proc, "exe"))
		if err != nil {
			// Another user's or a kernel process: its cache directory is
			// not this root unless it names it, which we cannot read.
			continue
		}
		if !strings.Contains(filepath.Base(strings.TrimSuffix(exe, " (deleted)")), "peeragent") {
			continue
		}
		env, err := os.ReadFile(filepath.Join(proc, "environ"))
		if err != nil {
			out = append(out, fmt.Sprintf("pid %d %s: environment unreadable", pid, exe))
			continue
		}
		procRoot := stateDirFromEnviron(env)
		clear(env)
		if procRoot == "" {
			procRoot = defaultRoot
		} else if !filepath.IsAbs(procRoot) {
			if cwd, err := os.Readlink(filepath.Join(proc, "cwd")); err == nil {
				procRoot = filepath.Join(cwd, procRoot)
			}
		}
		if filepath.Clean(procRoot) != filepath.Clean(root) {
			continue
		}
		var st syscall.Stat_t
		key := ""
		if syscall.Stat(filepath.Join(proc, "exe"), &st) == nil {
			key = fmt.Sprintf("%d:%d", st.Dev, st.Ino)
		}
		marked, seen := images[key]
		if !seen || key == "" {
			marked = imageHasMarker(filepath.Join(proc, "exe"))
			if key != "" {
				images[key] = marked
			}
		}
		if !marked {
			out = append(out, fmt.Sprintf("pid %d %s", pid, exe))
		}
	}
	return out, nil
}

func imageHasMarker(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	marker := []byte(ProtocolMarker)
	buf := make([]byte, 1<<20+len(marker))
	carry := 0
	for {
		n, err := io.ReadFull(f, buf[carry:])
		total := carry + n
		if bytes.Contains(buf[:total], marker) {
			return true
		}
		if err != nil {
			return false
		}
		carry = copy(buf, buf[total-len(marker):total])
	}
}
