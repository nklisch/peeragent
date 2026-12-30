package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/nklisch/peeragent/internal/jobs"
)

// RunnerWait is a folder holding a wait written outside peeragent: peeragent
// reads only wait.json and <revision>/result, and knows nothing of whoever
// writes them.
const RunnerWait = "wait"

// errWaitResultChanged says a wait's revision moved or its result was withdrawn
// between reading it and claiming the turn's resume under the turn's lock.
var errWaitResultChanged = errors.New("wait revision or result changed before resume")

// errWaitWithdrawn says a wait's writer closed it: nobody will answer it.
var errWaitWithdrawn = errors.New("wait withdrawn")

type waitFileSpec struct {
	Revision json.RawMessage `json:"revision"`
	State    string          `json:"state,omitempty"`
}

type waitFileResult struct {
	State json.RawMessage `json:"state"`
	Lines []string        `json:"lines"`
}

// waitOutcome carries what a wait set produced when its members settled: the
// text lines for the resume prompt, the revision and result observed for each settled
// wait folder (rechecked under the turn's lock), and whether any required
// non-wait member ended. Gone holds the wait folders that no longer count:
// withdrawn ones, and those that cannot be read. GaveUp says that one of the
// latter ended the wait while others were still open: the turn is woken to hear
// it, since nothing else would.
type waitOutcome struct {
	Lines         []string
	Results       map[string]waitPollHit
	Gone          map[string]error
	GaveUp        bool
	NonWaitEnded  bool
	Failed        bool
	FailedHandles []string
	Open          []jobs.WaitMember
	OpenOptional  []jobs.WaitMember
	Upgrade       bool
}

func resolveWaitFolder(dir, raw string) (string, error) {
	path := strings.TrimSpace(raw)
	if path == "" {
		return "", errors.New("wait handle names no folder")
	}
	if !filepath.IsAbs(path) && strings.TrimSpace(dir) != "" {
		path = filepath.Join(dir, path)
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("resolve wait folder %q: %w", raw, err)
	}
	return filepath.Clean(abs), nil
}

// parseWaitRevision accepts a non-negative integer or a single safe path
// segment string as a wait's revision.
func parseWaitRevision(raw json.RawMessage) (string, error) {
	text := strings.TrimSpace(string(raw))
	if text == "" || text == "null" {
		return "", errors.New("wait.json has no revision")
	}
	var rev string
	if strings.HasPrefix(text, "\"") {
		if err := json.Unmarshal(raw, &rev); err != nil {
			return "", fmt.Errorf("decode wait.json revision: %w", err)
		}
		rev = strings.TrimSpace(rev)
	} else {
		var n int64
		if err := json.Unmarshal(raw, &n); err != nil {
			return "", fmt.Errorf("decode wait.json revision: %w", err)
		}
		if n < 0 {
			return "", fmt.Errorf("wait.json revision must be non-negative, got %d", n)
		}
		rev = strconv.FormatInt(n, 10)
	}
	if rev == "" || rev == "." || rev == ".." || strings.ContainsAny(rev, "/\\\x00") || filepath.Base(rev) != rev {
		return "", fmt.Errorf("wait.json revision %q is not a single folder name", rev)
	}
	return rev, nil
}

// parseWaitState reads a result file's state: "true", "never", "limit" or
// "withdrawn" (accepting JSON true as "true").
func parseWaitState(raw json.RawMessage) (string, error) {
	text := strings.TrimSpace(string(raw))
	if text == "" || text == "null" {
		return "", errors.New("wait result has no state")
	}
	if text == "true" {
		return "true", nil
	}
	var state string
	if err := json.Unmarshal(raw, &state); err != nil {
		return "", fmt.Errorf("decode wait result state: %w", err)
	}
	return strings.TrimSpace(state), nil
}

func waitStateSettled(state string) bool {
	switch state {
	case "true", "never", "limit":
		return true
	default:
		return false
	}
}

func readWaitRevision(folder string) (string, error) {
	path := filepath.Join(folder, "wait.json")
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read %s: %w", path, err)
	}
	var spec waitFileSpec
	if err := json.Unmarshal(data, &spec); err != nil {
		return "", fmt.Errorf("decode %s: %w", path, err)
	}
	if spec.State == "withdrawn" {
		return "", fmt.Errorf("%s: %w%s", path, errWaitWithdrawn, withdrawnBecause(folder, spec))
	}
	rev, err := parseWaitRevision(spec.Revision)
	if err != nil {
		return "", fmt.Errorf("%s: %w", path, err)
	}
	return rev, nil
}

// withdrawnBecause is the reason a writer left in a withdrawn wait's result.
func withdrawnBecause(folder string, spec waitFileSpec) string {
	rev, err := parseWaitRevision(spec.Revision)
	if err != nil {
		return ""
	}
	res, found, err := readWaitResult(folder, rev)
	if err != nil || !found || res.State != "withdrawn" || len(res.Lines) == 0 {
		return ""
	}
	return ": " + strings.Join(res.Lines, "; ")
}

type parsedWaitResult struct {
	State string
	Lines []string
}

func (r parsedWaitResult) settled() bool {
	return waitStateSettled(r.State)
}

func (r parsedWaitResult) failed() bool {
	return r.State == "never"
}

func readWaitResult(folder, revision string) (parsedWaitResult, bool, error) {
	path := filepath.Join(folder, revision, "result")
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return parsedWaitResult{}, false, nil
	}
	if err != nil {
		return parsedWaitResult{}, false, fmt.Errorf("read %s: %w", path, err)
	}
	var raw waitFileResult
	if err := json.Unmarshal(data, &raw); err != nil {
		return parsedWaitResult{}, false, fmt.Errorf("decode %s: %w", path, err)
	}
	state, err := parseWaitState(raw.State)
	if err != nil {
		return parsedWaitResult{}, false, fmt.Errorf("%s: %w", path, err)
	}
	return parsedWaitResult{State: state, Lines: raw.Lines}, true, nil
}

// checkWaitMember verifies wait.json exists when a turn parks on wait:FOLDER,
// and reports whether its current revision already has a non-withdrawn result.
func checkWaitMember(dir string, handle RunnerHandle) (jobs.WaitMember, error) {
	folder, err := resolveWaitFolder(dir, handle.Handle)
	if err != nil {
		return jobs.WaitMember{}, err
	}
	rev, err := readWaitRevision(folder)
	if err != nil {
		return jobs.WaitMember{}, fmt.Errorf("wait handle %s: %w", handle.Given, err)
	}
	member := jobs.WaitMember{
		Kind:     RunnerWait,
		Handle:   folder,
		Required: true,
		State:    "waiting",
	}
	if handle.Given != folder {
		member.Given = handle.Given
	}
	res, found, err := readWaitResult(folder, rev)
	if err == nil && found {
		if res.settled() {
			member.State = res.State
			member.Ended = true
		} else if res.State == "withdrawn" {
			member.State = "withdrawn"
		}
	}
	return member, nil
}

// pollWaitMember checks whether folder's current revision in wait.json has a
// non-withdrawn result. Older revisions' results are ignored because only
// <current-revision>/result is read, and wait.json is checked again after
// reading result so a mid-read revision bump is passed over.
func pollWaitMember(folder string) (revision string, res parsedWaitResult, ended bool, err error) {
	rev1, err := readWaitRevision(folder)
	if err != nil {
		return "", parsedWaitResult{}, false, err
	}
	got, found, err := readWaitResult(folder, rev1)
	if err != nil || !found || !got.settled() {
		return rev1, parsedWaitResult{}, false, nil
	}
	rev2, err := readWaitRevision(folder)
	if err != nil || rev2 != rev1 {
		return rev2, parsedWaitResult{}, false, err
	}
	return rev1, got, true, nil
}

func waitResultSummary(folder string, res parsedWaitResult, ended, optional bool) string {
	label := "wait " + folder
	if optional {
		label += " (optional)"
	}
	if !ended {
		return label + " still waiting"
	}
	line := label + " ended: " + res.State
	if len(res.Lines) > 0 {
		line += "\n" + strings.Join(res.Lines, "\n")
	}
	return line
}

func goneSummary(folder string, err error) string {
	if errors.Is(err, errWaitWithdrawn) {
		return fmt.Sprintf("wait %s no longer counts (%v)", folder, err)
	}
	return fmt.Sprintf("wait %s can't be followed (%v)", folder, err)
}

// claimWithWaitResults runs under the job lock. Keep each settled result
// pinned through publication of the claim. Publishers withdraw the old
// result before advancing the revision. Waiting for a writer here could
// block cancellation, so a busy result yields to the next follow pass.
func claimWithWaitResults(set *jobs.WaitSet, outcome waitOutcome, claim func() error) error {
	if set == nil {
		return claim()
	}
	for _, m := range set.Members {
		if m.Kind != RunnerWait {
			continue
		}
		hit, ok := outcome.Results[m.Handle]
		if !ok {
			if _, gone := outcome.Gone[m.Handle]; gone {
				if _, _, _, err := pollWaitMember(m.Handle); err == nil {
					return errWaitResultChanged // It was written anew.
				}
				continue
			}
			if outcome.GaveUp || (outcome.Failed && set.Mode != jobs.WaitEvery) {
				continue
			}
			if set.Mode == jobs.WaitFirst {
				if !outcome.NonWaitEnded && len(outcome.Results) == 0 {
					return errWaitResultChanged
				}
			} else if m.Required {
				return errWaitResultChanged
			}
			continue
		}
		path := filepath.Join(m.Handle, hit.rev, "result")
		file, err := os.Open(path)
		if err != nil {
			return errWaitResultChanged
		}
		defer file.Close()
		locked, err := jobs.TryPinFile(file)
		if err != nil {
			return fmt.Errorf("lock wait result %s: %w", path, err)
		}
		if !locked {
			return fmt.Errorf("wait result %s is changing: %w", path, jobs.ErrLockBusy)
		}
		// An atomic rename between open and lock leaves us holding the
		// previous file. Only a lock on the current file protects the read.
		info, err := file.Stat()
		if err != nil {
			return err
		}
		if current, err := os.Stat(path); err != nil || !os.SameFile(info, current) {
			return errWaitResultChanged
		}
		rev, res, ended, err := pollWaitMember(m.Handle)
		if err != nil || !ended || rev != hit.rev || res.State != hit.res.State || !slices.Equal(res.Lines, hit.res.Lines) {
			return errWaitResultChanged
		}
	}
	return claim()
}
