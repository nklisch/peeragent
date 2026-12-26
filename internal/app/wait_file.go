package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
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

type waitFileSpec struct {
	Revision json.RawMessage `json:"revision"`
	Step     string          `json:"step,omitempty"`
	Name     string          `json:"name,omitempty"`
}

type waitFileResult struct {
	State json.RawMessage `json:"state"`
	Lines []string        `json:"lines"`
}

// waitOutcome carries what a wait set produced when its members settled: the
// text lines for the resume prompt, the revision observed for each required
// wait folder (rechecked under the turn's lock), and whether any required
// non-wait member ended.
type waitOutcome struct {
	Lines        []string
	WaitRevs     map[string]string
	NonWaitEnded bool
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
	rev, err := parseWaitRevision(spec.Revision)
	if err != nil {
		return "", fmt.Errorf("%s: %w", path, err)
	}
	return rev, nil
}

type parsedWaitResult struct {
	State string
	Lines []string
}

func (r parsedWaitResult) settled() bool {
	return waitStateSettled(r.State)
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
func pollWaitMember(folder string) (revision string, res parsedWaitResult, ended bool) {
	rev1, err := readWaitRevision(folder)
	if err != nil {
		return "", parsedWaitResult{}, false
	}
	got, found, err := readWaitResult(folder, rev1)
	if err != nil || !found || !got.settled() {
		return rev1, parsedWaitResult{}, false
	}
	rev2, err := readWaitRevision(folder)
	if err != nil || rev2 != rev1 {
		return rev2, parsedWaitResult{}, false
	}
	return rev1, got, true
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

// verifyWaitRevisions runs under the turn's lock before ClaimResume. Any wait
// member whose result was read must still be at that exact revision in
// wait.json with a non-withdrawn settled result, so an older or withdrawn
// result never wakes the turn.
func verifyWaitRevisions(set *jobs.WaitSet, outcome waitOutcome) error {
	if set == nil {
		return nil
	}
	hasWait := false
	for _, m := range set.Members {
		if m.Kind == RunnerWait {
			hasWait = true
			break
		}
	}
	if !hasWait {
		return nil
	}
	checkOne := func(folder, wantRev string) error {
		if wantRev == "" {
			return errWaitResultChanged
		}
		rev, err := readWaitRevision(folder)
		if err != nil || rev != wantRev {
			return errWaitResultChanged
		}
		res, found, err := readWaitResult(folder, rev)
		if err != nil || !found || !res.settled() {
			return errWaitResultChanged
		}
		return nil
	}
	for folder, wantRev := range outcome.WaitRevs {
		if err := checkOne(folder, wantRev); err != nil {
			return err
		}
	}
	if set.Mode == jobs.WaitFirst {
		if !outcome.NonWaitEnded && len(outcome.WaitRevs) == 0 {
			return errWaitResultChanged
		}
		return nil
	}
	for _, m := range set.Members {
		if m.Kind != RunnerWait || !m.Required {
			continue
		}
		if err := checkOne(m.Handle, outcome.WaitRevs[m.Handle]); err != nil {
			return err
		}
	}
	return nil
}
