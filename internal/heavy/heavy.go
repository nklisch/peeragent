// Package heavy provides best-effort integration with the optional heavy client.
// A missing client, old client, or unavailable dashboard never fails a job.
package heavy

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"time"
)

type Step struct {
	Job     string `json:"job"`
	State   string `json:"state"`
	Command string `json:"command"`
}

func LaunchEnvironment(env []string) []string {
	get := func(key string) string {
		for _, entry := range env {
			name, value, _ := strings.Cut(entry, "=")
			if strings.EqualFold(name, key) {
				return strings.TrimSpace(value)
			}
		}
		return ""
	}
	// The heavy client's own owner order.
	owner := ""
	for _, key := range []string{"HEAVY_SESSION", "CODEX_THREAD_ID", "CLAUDE_CODE_SESSION_ID", "CLAUDE_SESSION_ID"} {
		if owner = get(key); owner != "" {
			break
		}
	}
	if owner == "" {
		return env
	}
	lineage := get("HEAVY_PARENT_SESSIONS")
	if lineage != "" {
		lineage += ":"
	}
	lineage += owner
	out := make([]string, 0, len(env)+1)
	for _, entry := range env {
		key, _, _ := strings.Cut(entry, "=")
		if !strings.EqualFold(key, "HEAVY_PARENT_SESSIONS") {
			out = append(out, entry)
		}
	}
	return append(out, "HEAVY_PARENT_SESSIONS="+lineage)
}

type job struct {
	ID      string   `json:"id"`
	Job     string   `json:"job"`
	PID     int      `json:"pid"`
	State   string   `json:"state"`
	Owner   string   `json:"owner"`
	Owners  []string `json:"owners"`
	Command string   `json:"command"`
	Argv    []string `json:"argv"`
}

func decode(data []byte) ([]job, bool) {
	var list []job
	if err := json.Unmarshal(data, &list); err == nil {
		return list, true
	}
	var overview struct {
		Jobs    []job `json:"jobs"`
		Queued  []job `json:"queued"`
		Running []job `json:"running"`
	}
	if err := json.Unmarshal(data, &overview); err != nil {
		return nil, false
	}
	return append(append(overview.Jobs, overview.Queued...), overview.Running...), true
}

// liveStates are the states of a heavy job that has not ended.
var liveStates = map[string]bool{"queued": true, "placing": true, "preparing": true, "running": true, "collecting": true, "awaiting_client": true}

// Live says whether a heavy job in this state has not ended.
func Live(state string) bool { return liveStates[state] }

// snapshot reads heavy's overview. known is false when heavy is installed and
// gave no usable answer within limit; a machine without heavy has no jobs.
func snapshot(limit time.Duration) (list []job, known bool) {
	defer func() {
		if !known {
			_, err := exec.LookPath("heavy")
			known = err != nil
		}
	}()
	url := os.Getenv("HEAVYD_DASHBOARD")
	if url == "" {
		url = "http://127.0.0.1:8473/api/overview"
	}
	client := &http.Client{Timeout: limit}
	response, err := client.Get(url)
	if err != nil {
		return nil, false
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, false
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, 64<<20))
	if err != nil {
		return nil, false
	}
	return decode(data)
}

// Pending lists the live heavy jobs that rootPID's processes or session own.
// known is false when heavy did not answer: no steps then means nothing.
func Pending(rootPID int, session string, limit time.Duration) (pending []Step, known bool) {
	list, known := snapshot(limit)
	if len(list) == 0 {
		return nil, known
	}
	processes := processSnapshot()
	seen := map[string]bool{}
	for _, item := range list {
		if !Live(item.State) {
			continue
		}
		owned := descended(item.PID, rootPID, processes)
		if session != "" {
			owned = owned || item.Owner == session
			for _, owner := range item.Owners {
				owned = owned || owner == session
			}
		}
		if !owned {
			continue
		}
		id := item.ID
		if id == "" {
			id = item.Job
		}
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		command := item.Command
		if command == "" {
			command = strings.Join(item.Argv, " ")
		}
		pending = append(pending, Step{Job: id, State: item.State, Command: command})
	}
	return pending, known
}

type process struct{ parent, session int }

func descended(pid, root int, processes map[int]process) bool {
	if root <= 1 || pid <= 1 {
		return false
	}
	seen := map[int]bool{}
	for pid > 1 && !seen[pid] {
		if pid == root {
			return true
		}
		seen[pid] = true
		entry, ok := processes[pid]
		if !ok {
			return false
		}
		// Detached workers own a session. Its identity survives a target exiting
		// and orphaning a queued heavy client before handback.
		if entry.session == root {
			return true
		}
		pid = entry.parent
	}
	return false
}
