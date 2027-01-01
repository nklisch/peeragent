package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nklisch/peeragent/internal/executil"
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

// errWaitWriterGone says the process, service or heavy job declared to fill a
// wait folder ended without writing a settled result: nothing will fill it.
var errWaitWriterGone = errors.New("wait writer gone")

var (
	scopeUnitForPID     = executil.ScopeUnitForPID
	checkWaitService    = defaultCheckWaitService
	writerCheckInterval = 5 * time.Second
)

// waitFileWriter declares what outside the parking turn will write
// <revision>/result into a wait folder.
type waitFileWriter struct {
	Kind      string `json:"kind,omitempty"`
	Unit      string `json:"unit,omitempty"`
	Handle    string `json:"handle,omitempty"`
	PID       int    `json:"pid,omitempty"`
	BootID    string `json:"boot_id,omitempty"`
	StartTime string `json:"start_time,omitempty"`
	PIDNS     string `json:"pid_ns,omitempty"`
}

func (w *waitFileWriter) same(other *waitFileWriter) bool {
	if w == nil || other == nil {
		return w == other
	}
	return *w == *other
}

type waitFileSpec struct {
	Revision json.RawMessage `json:"revision"`
	State    string          `json:"state,omitempty"`
	Writer   *waitFileWriter `json:"writer,omitempty"`
	// Holder is what a wait tool writes about who asked for the wait. Such a tool fills the folder from its own
	// service, and its earlier versions named no writer, so a folder that carries one is accepted without.
	Holder json.RawMessage `json:"holder,omitempty"`
}

// fromWaitTool reports a folder that a wait tool made, as against one a turn wrote by hand.
func (s waitFileSpec) fromWaitTool() bool {
	h := bytes.TrimSpace(s.Holder)
	return len(h) > 0 && !bytes.Equal(h, []byte("null"))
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
	Outpaced      bool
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

func readWaitSpec(folder string) (waitFileSpec, string, error) {
	path := filepath.Join(folder, "wait.json")
	data, err := os.ReadFile(path)
	if err != nil {
		return waitFileSpec{}, "", fmt.Errorf("read %s: %w", path, err)
	}
	var spec waitFileSpec
	if err := json.Unmarshal(data, &spec); err != nil {
		return waitFileSpec{}, "", fmt.Errorf("decode %s: %w", path, err)
	}
	if spec.State == "withdrawn" {
		return spec, "", fmt.Errorf("%s: %w%s", path, errWaitWithdrawn, withdrawnBecause(folder, spec))
	}
	rev, err := parseWaitRevision(spec.Revision)
	if err != nil {
		return spec, "", fmt.Errorf("%s: %w", path, err)
	}
	return spec, rev, nil
}

func readWaitRevision(folder string) (string, error) {
	_, rev, err := readWaitSpec(folder)
	return rev, err
}

func defaultCheckWaitService(ctx context.Context, unit string) (active bool, state string, err error) {
	checkCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, runErr := exec.CommandContext(checkCtx, "systemctl", "--user", "is-active", unit).CombinedOutput()
	text := strings.TrimSpace(string(out))
	if first, _, ok := strings.Cut(text, "\n"); ok {
		text = strings.TrimSpace(first)
	}
	switch text {
	case "active", "activating", "reloading":
		return true, text, nil
	case "inactive", "failed", "deactivating":
		return false, text, nil
	default:
		if runErr != nil {
			return false, text, fmt.Errorf("systemctl --user is-active %s: %s (%w)", unit, text, runErr)
		}
		return false, text, nil
	}
}

func heavyWriterEnded(ctx context.Context, dir string, run func(context.Context, string, string, ...string) (int, string, string), handle string) (ended bool, state string) {
	parsed, err := ParseRunnerHandle(handle)
	if err != nil || parsed.Kind != RunnerHeavy {
		return false, ""
	}
	checkCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	_, out, _ := run(checkCtx, dir, "heavy", "wait", "--all", "--longest", "1s", "--json", parsed.Handle)
	var result heavyWaitResult
	if json.Unmarshal([]byte(out), &result) != nil {
		return false, ""
	}
	cause := result.Contract.Cause
	if result.Contract.Kind == "Refused" && cause.Source == RunnerHeavy &&
		(cause.Code == "not_found" || cause.Code == "wait_refused") {
		return true, cause.Code
	}
	for _, a := range result.Handles {
		if a.ended() {
			return true, a.State
		}
	}
	return false, ""
}

func verifyWaitWriterAtPark(ctx context.Context, dir, given string, writer *waitFileWriter, selfScope string, workerPID int, checkTurn bool) (*jobs.ProcessIdentity, error) {
	if writer == nil || strings.TrimSpace(writer.Kind) == "" {
		return nil, fmt.Errorf("wait handle %s has no declared writer in wait.json: a process started inside a turn dies when the turn ends, so nothing would fill the folder. Submit the work with `heavy --detach` and park on its heavy handle, use the wait tool (which runs a user service), or declare a live outside writer (`\"writer\": {\"kind\":\"service\",\"unit\":\"...\"}`, `{\"kind\":\"heavy\",\"handle\":\"...\"}`, or `{\"kind\":\"process\",\"pid\":N}`) in wait.json", given)
	}
	switch strings.TrimSpace(writer.Kind) {
	case "service":
		unit := strings.TrimSpace(writer.Unit)
		if unit == "" || strings.ContainsAny(unit, "/\\ \t\n\r") {
			return nil, fmt.Errorf("wait handle %s has invalid service writer unit %q", given, writer.Unit)
		}
		active, state, err := checkWaitService(ctx, unit)
		if err != nil {
			return nil, fmt.Errorf("wait handle %s cannot verify writer service %q: %w; start or enable the service, or run the work through `heavy --detach`", given, unit, err)
		}
		if !active {
			return nil, fmt.Errorf("wait handle %s's writer service %q is %s, not active; start or enable the service before parking, or run the work through `heavy --detach`", given, unit, state)
		}
		return nil, nil
	case "heavy":
		rawHandle := strings.TrimSpace(writer.Handle)
		if rawHandle == "" {
			return nil, fmt.Errorf("wait handle %s's heavy writer names no handle", given)
		}
		parsed, err := ParseRunnerHandle(rawHandle)
		if err != nil || parsed.Kind != RunnerHeavy {
			return nil, fmt.Errorf("wait handle %s's heavy writer %q is not a heavy handle", given, rawHandle)
		}
		checked, err := checkHandlesForScope(ctx, dir, []RunnerHandle{parsed}, selfScope, 0, checkTurn)
		if err != nil {
			return nil, fmt.Errorf("wait handle %s's writer: %w", given, err)
		}
		if len(checked) > 0 && checked[0].Ended {
			return nil, fmt.Errorf("wait handle %s's writer heavy job %s has already ended (%s) without writing a result; nothing will fill the folder", given, checked[0].Handle, checked[0].State)
		}
		return nil, nil
	case "process":
		if writer.PID <= 1 {
			return nil, fmt.Errorf("wait handle %s's process writer has invalid pid %d", given, writer.PID)
		}
		id := jobs.ProcessIdentity{
			PID:       writer.PID,
			BootID:    writer.BootID,
			StartTime: writer.StartTime,
			PIDNS:     writer.PIDNS,
		}
		chk := id.Check()
		if chk.Gone {
			return nil, fmt.Errorf("wait handle %s's writer process %d is already gone (%s); nothing will fill the folder", given, writer.PID, chk.Evidence)
		}
		if chk.PIDExists == nil || !*chk.PIDExists {
			return nil, fmt.Errorf("wait handle %s's writer process %d could not be verified live (%s); nothing will fill the folder", given, writer.PID, chk.Evidence)
		}
		if checkTurn {
			if selfUnit := executil.ScopeUnitName(selfScope); selfUnit != "" {
				if pidUnit := scopeUnitForPID(writer.PID); pidUnit != "" && pidUnit == selfUnit {
					return nil, fmt.Errorf("wait handle %s's writer process %d sits in this turn's own scope (%s) and dies when this turn ends; run it through `heavy --detach` or a user service outside the turn", given, writer.PID, selfUnit)
				}
			}
			if writer.PID == os.Getpid() || writer.PID == os.Getppid() || (workerPID > 1 && executil.HasAncestorPID(writer.PID, workerPID)) {
				return nil, fmt.Errorf("wait handle %s's writer process %d belongs to this turn and dies when this turn ends; run it through `heavy --detach` or a user service outside the turn", given, writer.PID)
			}
		}
		identified := jobs.IdentifyProcess(writer.PID)
		if id.StartTime != "" {
			identified.StartTime = id.StartTime
		}
		if id.BootID != "" {
			identified.BootID = id.BootID
		}
		if id.PIDNS != "" {
			identified.PIDNS = id.PIDNS
		}
		return &identified, nil
	default:
		return nil, fmt.Errorf("wait handle %s has unsupported writer kind %q (expected \"service\", \"heavy\", or \"process\")", given, writer.Kind)
	}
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
// verifies its declared outside writer unless the current revision is already
// settled, and reports whether its current revision already has a non-withdrawn
// result.
func checkWaitMember(ctx context.Context, dir string, handle RunnerHandle, selfScope string, workerPID int, checkTurn bool) (jobs.WaitMember, error) {
	folder, err := resolveWaitFolder(dir, handle.Handle)
	if err != nil {
		return jobs.WaitMember{}, err
	}
	spec, rev, err := readWaitSpec(folder)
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
			return member, nil
		} else if res.State == "withdrawn" {
			member.State = "withdrawn"
		}
	}
	if spec.Writer == nil && spec.fromWaitTool() {
		return member, nil
	}
	writerProc, err := verifyWaitWriterAtPark(ctx, dir, handle.Given, spec.Writer, selfScope, workerPID, checkTurn)
	if err != nil {
		// Recheck result once in case a fast writer finished just before exit.
		if res2, found2, err2 := readWaitResult(folder, rev); err2 == nil && found2 && res2.settled() {
			member.State = res2.State
			member.Ended = true
			return member, nil
		}
		return jobs.WaitMember{}, err
	}
	member.WriterProcess = writerProc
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

// pollWaitMemberWithWriter polls a wait folder and also checks whether its
// declared writer is gone without writing a settled result. Process writers are
// checked on every poll; external writers (service, heavy) when checkExternal
// is true.
func pollWaitMemberWithWriter(
	ctx context.Context,
	dir string,
	run func(context.Context, string, string, ...string) (int, string, string),
	member jobs.WaitMember,
	checkExternal bool,
) (revision string, res parsedWaitResult, ended bool, err error) {
	folder := member.Handle
	spec1, rev1, err := readWaitSpec(folder)
	if err != nil {
		return "", parsedWaitResult{}, false, err
	}
	got, found, err := readWaitResult(folder, rev1)
	if err == nil && found && got.settled() {
		rev2, err2 := readWaitRevision(folder)
		if err2 != nil || rev2 != rev1 {
			return rev2, parsedWaitResult{}, false, err2
		}
		return rev1, got, true, nil
	}
	writer := spec1.Writer
	if writer == nil {
		return rev1, parsedWaitResult{}, false, nil
	}
	var goneReason string
	switch strings.TrimSpace(writer.Kind) {
	case "process":
		if writer.PID > 1 {
			id := jobs.ProcessIdentity{
				PID:       writer.PID,
				BootID:    writer.BootID,
				StartTime: writer.StartTime,
				PIDNS:     writer.PIDNS,
			}
			if id.StartTime == "" && member.WriterProcess != nil && member.WriterProcess.PID == writer.PID {
				id = *member.WriterProcess
			}
			if chk := id.Check(); chk.Gone {
				goneReason = fmt.Sprintf("writer process %d is gone (%s)", id.PID, chk.Evidence)
			}
		}
	case "service":
		if checkExternal && strings.TrimSpace(writer.Unit) != "" {
			if active, state, svcErr := checkWaitService(ctx, strings.TrimSpace(writer.Unit)); svcErr == nil && !active {
				goneReason = fmt.Sprintf("writer service %q is %s", strings.TrimSpace(writer.Unit), state)
			}
		}
	case "heavy":
		if checkExternal && strings.TrimSpace(writer.Handle) != "" {
			if run == nil {
				run = runCommand
			}
			if ended, state := heavyWriterEnded(ctx, dir, run, strings.TrimSpace(writer.Handle)); ended {
				goneReason = fmt.Sprintf("writer heavy job %s ended (%s)", strings.TrimSpace(writer.Handle), state)
			}
		}
	}
	if goneReason == "" {
		return rev1, parsedWaitResult{}, false, nil
	}
	// Recheck wait.json and result once to avoid racing a writer that wrote
	// the result or handed off to a new writer right before exiting.
	spec2, rev2, err2 := readWaitSpec(folder)
	if err2 != nil {
		return "", parsedWaitResult{}, false, err2
	}
	if got2, found2, rerr := readWaitResult(folder, rev2); rerr == nil && found2 && got2.settled() {
		return rev2, got2, true, nil
	}
	if rev2 != rev1 || !spec2.Writer.same(writer) {
		return rev2, parsedWaitResult{}, false, nil
	}
	return rev1, parsedWaitResult{}, false, fmt.Errorf("%s without writing a result: %w", goneReason, errWaitWriterGone)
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
	if errors.Is(err, errWaitWriterGone) {
		return fmt.Sprintf("wait %s will never settle (%v)", folder, err)
	}
	return fmt.Sprintf("wait %s can't be followed (%v)", folder, err)
}

// claimWithWaitResults runs under the job lock. Keep each settled result
// pinned through publication of the claim. Publishers withdraw the old
// result before advancing the revision. Waiting for a writer here could
// block cancellation, so a busy result yields to the next follow pass.
func claimWithWaitResults(ctx context.Context, dir string, set *jobs.WaitSet, outcome waitOutcome, claim func() error) error {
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
				if _, _, _, err := pollWaitMemberWithWriter(ctx, dir, runCommand, m, true); err == nil {
					return errWaitResultChanged // It was written anew.
				}
				continue
			}
			if outcome.Outpaced || outcome.GaveUp || (outcome.Failed && set.Mode != jobs.WaitEvery) {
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
