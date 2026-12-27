package app

import (
	"bytes"
	"os"
	"strconv"
	"strings"
	"time"
)

// clockTicks is the kernel's USER_HZ, 100 on every platform Linux runs Go on.
const clockTicks = 100

// commandSince finds what a worker's turn has sat in since its last event: the
// first process below it that started about then or later. What started before
// it (the agent itself, its tool servers) is no command of that step.
func commandSince(worker int, last time.Time) (heldCommand, bool) {
	uptime, err := os.ReadFile("/proc/uptime")
	if err != nil {
		return heldCommand{}, false
	}
	up, err := strconv.ParseFloat(strings.Fields(string(uptime))[0], 64)
	if err != nil {
		return heldCommand{}, false
	}
	boot := time.Now().Add(-time.Duration(up * float64(time.Second)))
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return heldCommand{}, false
	}
	children := map[int][]int{}
	started := map[int]time.Time{}
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue
		}
		stat, err := os.ReadFile("/proc/" + entry.Name() + "/stat")
		if err != nil {
			continue
		}
		fields := strings.Fields(string(stat[bytes.LastIndexByte(stat, ')')+1:]))
		if len(fields) < 20 {
			continue
		}
		parent, _ := strconv.Atoi(fields[1])
		ticks, _ := strconv.ParseInt(fields[19], 10, 64)
		children[parent] = append(children[parent], pid)
		started[pid] = boot.Add(time.Duration(ticks) * time.Second / clockTicks)
	}
	var found heldCommand
	below := append([]int(nil), children[worker]...)
	for len(below) > 0 {
		pid := below[0]
		below = append(below[1:], children[pid]...)
		since := started[pid]
		if since.Before(last.Add(-5*time.Second)) || found.Line != "" && !since.Before(found.Since) {
			continue
		}
		raw, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/cmdline")
		if err != nil || len(raw) == 0 {
			continue
		}
		line := strings.TrimSpace(strings.ReplaceAll(string(raw), "\x00", " "))
		found = heldCommand{Line: line, Since: since}
	}
	return found, found.Line != ""
}
