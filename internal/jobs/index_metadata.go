package jobs

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

func ioWorkers(n int) int {
	limit := runtime.GOMAXPROCS(0) * 2
	if limit < 8 {
		limit = 8
	}
	if limit > 32 {
		limit = 32
	}
	if n < limit {
		return n
	}
	return limit
}

const maxIndexedJobs = 10000

const IndexedOnlyWarning = "Indexed metadata only; local job files and logs are unavailable."

// IndexedJob is enough to find and resume a conversation after its worktree is
// removed. Prompts, messages, mailboxes, and raw logs stay in their existing stores.
type IndexedJob struct {
	Worker *ProcessIdentity `json:"worker,omitempty"`
	ID     string           `json:"id"`
	Agent  string           `json:"agent"`
	Model  string           `json:"model"`
	Effort string           `json:"effort"`
	// Access is the job's access mode, which a resume of its session keeps.
	Access       string `json:"access,omitempty"`
	CWD          string `json:"cwd"`
	Status       Status `json:"status"`
	AgentSession string `json:"agent_session"`
	Account      string `json:"account,omitempty"`
	// SessionAccount is the pool account AgentSession lives on.
	SessionAccount string     `json:"session_account,omitempty"`
	Summary        string     `json:"summary,omitempty"`
	FailureReason  string     `json:"failure_reason,omitempty"`
	Failure        string     `json:"failure,omitempty"`
	ExitCode       int        `json:"exit_code"`
	StopReason     string     `json:"stop_reason,omitempty"`
	StopMessage    string     `json:"stop_message,omitempty"`
	StartedAt      time.Time  `json:"started_at"`
	FinishedAt     *time.Time `json:"finished_at,omitempty"`
	// Turn is the sealed turn's end kind. The catalog keeps it; the legacy
	// compact file format does not carry it.
	Turn string `json:"-"`
	// LastEventAt and LastMessage are the progress a meaningful save
	// coalesced, for the catalog only; raw progress stays in agent.log.
	LastEventAt *time.Time `json:"-"`
	LastMessage string     `json:"-"`
}

func JobIndexEntry(job Job) IndexedJob {
	entry := IndexedJob{Worker: job.Worker, ID: job.ID, Agent: job.Spec.Agent, Model: job.Spec.Model,
		Effort: job.Spec.Effort, Access: job.Spec.Access, CWD: job.CWD, Status: job.Status,
		AgentSession: job.Session(), Account: job.Account, SessionAccount: job.SessionAccount, StartedAt: job.CreatedAt}
	if IsTerminalStatus(job.Status) {
		entry.FinishedAt = &job.UpdatedAt
	}
	if job.TurnEnd != nil {
		entry.Turn = job.TurnEnd.Kind
	}
	return entry
}

// WriteIndexedJob only writes one snapshot. Launch/completion and legacy import
// prune once per operation; live session observations never scan the whole index.
func WriteIndexedJob(entry IndexedJob) (IndexedJob, error) {
	if err := ValidateID(entry.ID); err != nil {
		return entry, err
	}
	var err error
	entry.CWD, err = filepath.Abs(entry.CWD)
	if err != nil {
		return entry, err
	}
	if len(entry.Summary) > 600 {
		text := []rune(entry.Summary)
		if len(text) > 600 {
			entry.Summary = string(text[:599]) + "…"
		}
	}
	return entry, publish(func() error { return writeIndexedJobFile(entry) },
		func(sel Selection) error { return catalogPublishIndexed(sel, entry) })
}

func writeIndexedJobFile(entry IndexedJob) error {
	data, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	path, err := indexPath("jobs", entry.ID)
	if err != nil {
		return err
	}
	marker, err := indexPath("running", entry.ID)
	if err != nil {
		return err
	}
	if entry.Status == StatusRunning {
		if err = writeIndexFile(marker, nil); err != nil {
			return err
		}
	}
	if err = writeIndexFile(path, data); err != nil {
		return err
	}
	if IsTerminalStatus(entry.Status) {
		_ = os.Remove(marker)
	}
	return nil
}

func ReadIndexedJob(id string) (IndexedJob, bool, error) {
	if err := ValidateID(id); err != nil {
		return IndexedJob{}, false, err
	}
	if sel, err := readSelection(); err != nil {
		return IndexedJob{}, false, err
	} else if sel.Catalogued() {
		return catalogReadIndexed(sel, id)
	}
	path, err := indexPath("jobs", id)
	if err != nil {
		return IndexedJob{}, false, err
	}
	entry, err := readJobIndexFile(path)
	if err != nil {
		return entry, false, err
	}
	return entry, entry.ID != "" && entry.ID == id, nil
}

func readJobIndexFile(path string) (IndexedJob, error) {
	return readJobIndexFileBefore(path, time.Now().Add(-resultRetention))
}

func readJobIndexFileBefore(path string, before time.Time) (IndexedJob, error) {
	file, err := openFile(path)
	if os.IsNotExist(err) {
		return IndexedJob{}, nil
	}
	if err != nil {
		return IndexedJob{}, fmt.Errorf("read job index entry: %w", err)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return IndexedJob{}, err
	}
	if info.ModTime().Before(before) {
		return IndexedJob{}, nil
	}
	// The reader accepts old directory-only entries as well as current JSON.
	data, err := io.ReadAll(file)
	if err != nil {
		return IndexedJob{}, fmt.Errorf("read job index entry: %w", err)
	}
	return decodeJobIndex(data)
}

func IndexedJobs() ([]IndexedJob, error) {
	if sel, err := readSelection(); err != nil {
		return nil, err
	} else if sel.Catalogued() {
		rows, err := QueryCatalog(sel, CatalogQuery{RetainedOnly: true})
		if err != nil {
			return nil, err
		}
		out := make([]IndexedJob, 0, len(rows))
		for _, r := range rows {
			out = append(out, r.IndexedJob())
		}
		return out, nil
	}
	path, err := indexPath("jobs", "")
	if err != nil {
		return nil, err
	}
	dir := filepath.Dir(path)
	files, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("list job index: %w", err)
	}
	names := make([]string, 0, len(files))
	for _, file := range files {
		if !file.IsDir() && indexFileName(file.Name()) {
			names = append(names, file.Name())
		}
	}
	if len(names) == 0 {
		return nil, nil
	}
	before := time.Now().Add(-resultRetention)
	if len(names) < 32 {
		entries := make([]IndexedJob, 0, len(names))
		for _, name := range names {
			entry, err := readJobIndexFileBefore(filepath.Join(dir, name), before)
			if err != nil {
				return nil, err
			}
			if entry.CWD != "" {
				entries = append(entries, entry)
			}
		}
		return entries, nil
	}
	workers := ioWorkers(len(names))
	chunks := make([][]IndexedJob, workers)
	var next atomic.Int64
	var firstErr error
	var errOnce sync.Once
	var failed atomic.Bool
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			local := make([]IndexedJob, 0, len(names)/workers+1)
			for {
				if failed.Load() {
					return
				}
				idx := int(next.Add(1) - 1)
				if idx >= len(names) {
					chunks[worker] = local
					return
				}
				entry, err := readJobIndexFileBefore(filepath.Join(dir, names[idx]), before)
				if err != nil {
					errOnce.Do(func() {
						firstErr = err
						failed.Store(true)
					})
					return
				}
				if entry.CWD != "" {
					local = append(local, entry)
				}
			}
		}(w)
	}
	wg.Wait()
	if firstErr != nil {
		return nil, firstErr
	}
	total := 0
	for _, c := range chunks {
		total += len(c)
	}
	entries := make([]IndexedJob, 0, total)
	for _, c := range chunks {
		entries = append(entries, c...)
	}
	return entries, nil
}

func indexFileName(name string) bool {
	if len(name) != 64 {
		return false
	}
	for i := 0; i < 64; i++ {
		c := name[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func PruneJobIndex() error {
	if sel, err := readSelection(); err != nil {
		return err
	} else if sel.Catalogued() {
		// The catalog selects due work by index; launch and finish run the
		// bounded pass (MaintainCatalog) outside their locks instead.
		return nil
	}
	path, err := indexPath("jobs", "")
	if err != nil {
		return err
	}
	return pruneJobIndex(filepath.Dir(path), time.Now().Add(-resultRetention), maxIndexedJobs)
}

func pruneJobIndex(dir string, before time.Time, limit int) error {
	files, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var entries []os.FileInfo
	for _, file := range files {
		if file.IsDir() || !indexFileName(file.Name()) {
			continue
		}
		info, err := file.Info()
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		entries = append(entries, info)
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].ModTime().Equal(entries[j].ModTime()) {
			return entries[i].Name() < entries[j].Name()
		}
		return entries[i].ModTime().After(entries[j].ModTime())
	})
	for i, entry := range entries {
		if i < limit && !entry.ModTime().Before(before) {
			continue
		}
		if err := os.Remove(filepath.Join(dir, entry.Name())); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("prune job index entry: %w", err)
		}
	}
	return nil
}

// RunningIndex reads the canonical job snapshots through a small directory
// of candidate filenames. Seed once for jobs launched before this index
// existed. Writers publish a marker before publishing a running snapshot,
// so even a concurrent seed or an interrupted write can only add candidates.
func RunningIndex() ([]IndexedJob, error) {
	if sel, err := readSelection(); err != nil {
		return nil, err
	} else if sel.Catalogued() {
		rows, err := QueryCatalog(sel, CatalogQuery{Running: true})
		if err != nil {
			return nil, err
		}
		out := make([]IndexedJob, 0, len(rows))
		for _, r := range rows {
			out = append(out, r.IndexedJob())
		}
		return out, nil
	}
	path, err := indexPath("running", "")
	if err != nil {
		return nil, err
	}
	dir := filepath.Dir(path)
	ready := filepath.Join(dir, "ready")
	if _, err = os.Stat(ready); os.IsNotExist(err) {
		entries, err := IndexedJobs()
		if err != nil {
			return nil, err
		}
		for _, e := range entries {
			if e.Status == StatusRunning {
				marker, err := indexPath("running", e.ID)
				if err != nil {
					return nil, err
				}
				if err = writeIndexFile(marker, nil); err != nil {
					return nil, err
				}
			}
		}
		if err = writeIndexFile(ready, nil); err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	}
	files, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var out []IndexedJob
	jobsDir := filepath.Join(filepath.Dir(dir), "jobs")
	for _, f := range files {
		if !indexFileName(f.Name()) {
			continue
		}
		entry, err := readJobIndexFile(filepath.Join(jobsDir, f.Name()))
		if err != nil {
			return nil, err
		}
		if entry.Status == StatusRunning {
			out = append(out, entry)
		} else if IsTerminalStatus(entry.Status) {
			_ = os.Remove(filepath.Join(dir, f.Name()))
		}
	}
	return out, nil
}

// FileRunningCandidates reads index/running on the file protocol without
// seeding or creating index/running/ready. Stale markers whose index/jobs
// snapshot is already terminal (or whose snapshot expired/vanished long ago)
// are dropped so live listings stop revisiting them.
func FileRunningCandidates() (map[string]IndexedJob, error) {
	path, err := indexPath("running", "")
	if err != nil {
		return nil, err
	}
	dir := filepath.Dir(path)
	files, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return map[string]IndexedJob{}, nil
	}
	if err != nil {
		return nil, err
	}
	out := make(map[string]IndexedJob, len(files))
	jobsDir := filepath.Join(filepath.Dir(dir), "jobs")
	for _, f := range files {
		if !indexFileName(f.Name()) {
			continue
		}
		entry, err := readJobIndexFile(filepath.Join(jobsDir, f.Name()))
		if err != nil {
			return nil, err
		}
		if entry.Status == StatusRunning && entry.ID != "" {
			out[entry.ID] = entry
			continue
		}
		if IsTerminalStatus(entry.Status) {
			_ = os.Remove(filepath.Join(dir, f.Name()))
			continue
		}
		if entry.ID == "" {
			if info, err := f.Info(); err == nil && time.Since(info.ModTime()) > time.Minute {
				_ = os.Remove(filepath.Join(dir, f.Name()))
			}
		}
	}
	return out, nil
}
