package jobs

import (
	"os"
	"strconv"
	"strings"
	"sync"
)

var (
	bootIDOnce  sync.Once
	bootIDValue string
)

func bootID() string {
	bootIDOnce.Do(func() {
		data, _ := os.ReadFile("/proc/sys/kernel/random/boot_id")
		bootIDValue = strings.TrimSpace(string(data))
	})
	return bootIDValue
}
func processStartTime(pid int) string {
	data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return ""
	}
	return linuxStartTime(string(data))
}

func pidNamespace(pid int) string {
	if pid <= 0 {
		return ""
	}
	target := "/proc/" + strconv.Itoa(pid) + "/ns/pid"
	if pid == os.Getpid() {
		target = "/proc/self/ns/pid"
	}
	ns, err := os.Readlink(target)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(ns)
}

func selfPIDNamespace() string { return pidNamespace(os.Getpid()) }

// inNestedPIDNamespace reports whether this process sees more than one PID
// level in /proc/self/status NSpid (i.e. it runs inside a container or sandbox
// PID namespace and cannot trust ESRCH for a host PID).
func inNestedPIDNamespace() bool {
	data, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "NSpid:") {
			return len(strings.Fields(strings.TrimPrefix(line, "NSpid:"))) > 1
		}
	}
	return false
}
func linuxStartTime(stat string) string {
	end := strings.LastIndexByte(stat, ')')
	if end < 0 {
		return ""
	}
	fields := strings.Fields(stat[end+1:])
	// Fields start at state (3); starttime is field 22.
	if len(fields) < 20 {
		return ""
	}
	return fields[19]
}
