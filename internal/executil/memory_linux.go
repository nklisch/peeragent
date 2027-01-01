//go:build linux

package executil

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

func hasUserBus() bool {
	if addr := os.Getenv("DBUS_SESSION_BUS_ADDRESS"); addr != "" {
		if rest, ok := strings.CutPrefix(addr, "unix:path="); ok {
			p := rest
			if i := strings.IndexAny(p, ",;"); i >= 0 {
				p = p[:i]
			}
			if p == "" {
				return false
			}
			_, err := os.Stat(p)
			return err == nil
		}
		return true
	}
	if dir := os.Getenv("XDG_RUNTIME_DIR"); dir != "" {
		_, err := os.Stat(filepath.Join(dir, "bus"))
		return err == nil
	}
	return false
}

func defaultSliceMemoryLimits() (maxBytes, swapBytes uint64, ok bool) {
	data, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0, 0, false
	}
	var memTotalKB uint64
	for _, line := range strings.Split(string(data), "\n") {
		if !strings.HasPrefix(line, "MemTotal:") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) >= 2 {
			memTotalKB, _ = strconv.ParseUint(fields[1], 10, 64)
		}
		break
	}
	if memTotalKB == 0 {
		return 0, 0, false
	}
	memBytes := memTotalKB * 1024
	// Default total when no ceiling is configured on peeragent.slice:
	// min(14 GiB, 45% of RAM) with swap min(4 GiB, 15% of RAM).
	maxBytes = (memBytes * 45) / 100
	if maxBytes > defaultMaxCapBytes {
		maxBytes = defaultMaxCapBytes
	}
	swapBytes = (memBytes * 15) / 100
	if swapBytes > defaultSwapCapBytes {
		swapBytes = defaultSwapCapBytes
	}
	return maxBytes, swapBytes, maxBytes > 0
}

func sliceCgroupSubpath(slice string) string {
	base := strings.TrimSuffix(slice, ".slice")
	parts := strings.Split(base, "-")
	segs := make([]string, len(parts))
	for i := range parts {
		segs[i] = strings.Join(parts[:i+1], "-") + ".slice"
	}
	return filepath.Join(segs...)
}

func scopeCgroupDir(slice, unit string) string {
	uid := os.Getuid()
	return filepath.Join(
		"/sys/fs/cgroup",
		"user.slice",
		fmt.Sprintf("user-%d.slice", uid),
		fmt.Sprintf("user@%d.service", uid),
		sliceCgroupSubpath(slice),
		unit,
	)
}

func (a *attemptScope) watch() {
	defer close(a.doneCh)
	dir := scopeCgroupDir(a.guard.slice, a.unit)
	evPath := filepath.Join(dir, "memory.events")
	peakPath := filepath.Join(dir, "memory.peak")

	var evFD, peakFD int
	evFD, peakFD = -1, -1
	for {
		fd, err := syscall.Open(evPath, syscall.O_RDONLY|syscall.O_CLOEXEC, 0)
		if err == nil {
			evFD = fd
			if pfd, perr := syscall.Open(peakPath, syscall.O_RDONLY|syscall.O_CLOEXEC, 0); perr == nil {
				peakFD = pfd
			}
			break
		}
		select {
		case <-a.stopCh:
			return
		case <-time.After(5 * time.Millisecond):
		}
	}
	defer func() {
		if evFD >= 0 {
			_ = syscall.Close(evFD)
		}
		if peakFD >= 0 {
			_ = syscall.Close(peakFD)
		}
	}()

	epfd, err := syscall.EpollCreate1(syscall.EPOLL_CLOEXEC)
	if err == nil {
		defer syscall.Close(epfd)
		event := syscall.EpollEvent{
			Events: syscall.EPOLLPRI | syscall.EPOLLERR,
			Fd:     int32(evFD),
		}
		if err := syscall.EpollCtl(epfd, syscall.EPOLL_CTL_ADD, evFD, &event); err != nil {
			_ = syscall.Close(epfd)
			epfd = -1
		}
	} else {
		epfd = -1
	}

	buf := make([]byte, 4096)
	peakBuf := make([]byte, 128)
	readSample := func() bool {
		if _, err := syscall.Seek(evFD, 0, 0); err != nil {
			return false
		}
		n, err := syscall.Read(evFD, buf)
		if err != nil {
			return false
		}
		kills := parseMemoryEventsOOMKills(string(buf[:n]))
		var peak uint64
		if peakFD >= 0 {
			if _, err := syscall.Seek(peakFD, 0, 0); err == nil {
				if pn, err := syscall.Read(peakFD, peakBuf); err == nil {
					peak = parseUintLine(string(peakBuf[:pn]))
				}
			}
		}
		a.recordSamples(kills, peak)
		return true
	}

	var events [4]syscall.EpollEvent
	for {
		if !readSample() {
			return
		}
		select {
		case <-a.stopCh:
			_ = readSample()
			return
		default:
		}
		if epfd >= 0 {
			_, err := syscall.EpollWait(epfd, events[:], 200)
			if err != nil && !errors.Is(err, syscall.EINTR) {
				return
			}
		} else {
			select {
			case <-a.stopCh:
				_ = readSample()
				return
			case <-time.After(100 * time.Millisecond):
			}
		}
	}
}

func parseMemoryEventsOOMKills(text string) int {
	for _, line := range strings.Split(text, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[0] == "oom_kill" {
			n, _ := strconv.Atoi(fields[1])
			return n
		}
	}
	return 0
}

func parseUintLine(text string) uint64 {
	v, _ := strconv.ParseUint(strings.TrimSpace(text), 10, 64)
	return v
}

func readCgroupOOMKills(dir string) int {
	data, err := os.ReadFile(filepath.Join(dir, "memory.events"))
	if err != nil {
		return 0
	}
	return parseMemoryEventsOOMKills(string(data))
}

func readCgroupPeakBytes(dir string) uint64 {
	data, err := os.ReadFile(filepath.Join(dir, "memory.peak"))
	if err != nil {
		return 0
	}
	return parseUintLine(string(data))
}

func readCgroupProcs(dir string) []string {
	data, err := os.ReadFile(filepath.Join(dir, "cgroup.procs"))
	if err != nil {
		return nil
	}
	var pids []int
	for _, line := range strings.Fields(string(data)) {
		pid, err := strconv.Atoi(line)
		if err == nil && pid > 0 {
			pids = append(pids, pid)
		}
	}
	if len(pids) == 0 {
		return nil
	}
	sort.Ints(pids)
	var out []string
	for _, pid := range pids {
		desc := describePID(pid)
		if desc == "" {
			continue
		}
		out = append(out, fmt.Sprintf("%d %s", pid, desc))
	}
	return out
}

func describePID(pid int) string {
	// Skip zombies or processes that already exited.
	if stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid)); err != nil {
		return ""
	} else if rparen := strings.LastIndexByte(string(stat), ')'); rparen >= 0 && rparen+2 < len(stat) {
		if stat[rparen+2] == 'Z' || stat[rparen+2] == 'X' {
			return ""
		}
	}
	if raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid)); err == nil && len(raw) > 0 {
		parts := strings.Split(strings.TrimRight(string(raw), "\x00"), "\x00")
		cmd := strings.TrimSpace(strings.Join(parts, " "))
		if cmd != "" {
			if len(cmd) > 120 {
				cmd = cmd[:119] + "…"
			}
			return cmd
		}
	}
	if comm, err := os.ReadFile(fmt.Sprintf("/proc/%d/comm", pid)); err == nil {
		return strings.TrimSpace(string(comm))
	}
	return ""
}

func readScopePressureDir(dir string) (memFullAvg60, cpuFullAvg60 float64, ok bool) {
	mem, memOK := readPressureFullAvg60(filepath.Join(dir, "memory.pressure"))
	cpu, cpuOK := readPressureFullAvg60(filepath.Join(dir, "cpu.pressure"))
	if !memOK && !cpuOK {
		return 0, 0, false
	}
	return mem, cpu, true
}

func readMachinePressureDir(dir string) (float64, bool) {
	highest, ok := 0.0, false
	for _, name := range []string{"cpu", "memory", "io"} {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			continue
		}
		if some, found := parsePressureAvg60(string(data), "some"); found {
			highest, ok = max(highest, some), true
		}
	}
	return highest, ok
}

func readPressureFullAvg60(path string) (float64, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	return parsePressureFullAvg60(string(data))
}

func parsePressureFullAvg60(text string) (float64, bool) {
	return parsePressureAvg60(text, "full")
}

func parsePressureAvg60(text, kind string) (float64, bool) {
	for _, line := range strings.Split(text, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 || fields[0] != kind {
			continue
		}
		for _, field := range fields[1:] {
			if raw, ok := strings.CutPrefix(field, "avg60="); ok {
				val, err := strconv.ParseFloat(raw, 64)
				if err == nil {
					return val, true
				}
			}
		}
	}
	return 0, false
}

func readProcessCgroupPath(pid string) string {
	data, err := os.ReadFile("/proc/" + pid + "/cgroup")
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(data), "\n") {
		if path, ok := strings.CutPrefix(line, "0::"); ok {
			return strings.TrimSpace(path)
		}
	}
	return ""
}

func currentScopeUnitLinux() string {
	p := readProcessCgroupPath("self")
	if p == "" {
		return ""
	}
	return ScopeUnitName(p)
}

func scopeUnitForPIDLinux(pid int) string {
	if pid <= 1 {
		return ""
	}
	p := readProcessCgroupPath(strconv.Itoa(pid))
	if p == "" {
		return ""
	}
	return ScopeUnitName(p)
}

func parentPIDLinux(pid int) int {
	if pid <= 1 {
		return 0
	}
	data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/status")
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(data), "\n") {
		if rest, ok := strings.CutPrefix(line, "PPid:"); ok {
			n, err := strconv.Atoi(strings.TrimSpace(rest))
			if err == nil && n > 0 {
				return n
			}
			return 0
		}
	}
	return 0
}

func inPeerSliceLinux() bool {
	p := readProcessCgroupPath("self")
	if p == "" {
		return false
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == PeerSlice {
			return true
		}
	}
	return false
}

func movePIDToScopeLinux(busctl string, pid int, slice, unit, description string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	args := []string{
		"--user", "call",
		"org.freedesktop.systemd1", "/org/freedesktop/systemd1",
		"org.freedesktop.systemd1.Manager", "StartTransientUnit",
		"ssa(sv)a(sa(sv))",
		unit, "replace", "4",
		"Description", "s", description,
		"Slice", "s", slice,
		"CollectMode", "s", "inactive-or-failed",
		"PIDs", "au", "1", strconv.Itoa(pid),
		"0",
	}
	out, err := exec.CommandContext(ctx, busctl, args...).CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if msg != "" {
			return fmt.Errorf("move pid %d to %s/%s: %w: %s", pid, slice, unit, err, msg)
		}
		return fmt.Errorf("move pid %d to %s/%s: %w", pid, slice, unit, err)
	}
	wantSuffix := "/" + sliceCgroupSubpath(slice) + "/" + unit
	pidStr := strconv.Itoa(pid)
	deadline := time.Now().Add(workerMoveTimeout)
	for {
		cg := readProcessCgroupPath(pidStr)
		if strings.HasSuffix(cg, wantSuffix) {
			return nil
		}
		if cg == "" {
			if _, statErr := os.Stat("/proc/" + pidStr); errors.Is(statErr, os.ErrNotExist) {
				return nil
			}
		}
		if !time.Now().Before(deadline) {
			return fmt.Errorf("pid %d did not appear in %s within %s (cgroup=%q)", pid, wantSuffix, workerMoveTimeout, cg)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
