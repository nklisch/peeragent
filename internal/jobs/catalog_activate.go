package jobs

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Activation switches one state root from the file indexes to the catalog
// under the exclusive mode guard. It never stops a process: it refuses while a
// peeragent process without the protocol marker may write this root, defers
// on a busy guard, and aborts to files when the import does not match its
// sources or the window runs out. A crash before selection leaves the files
// authoritative; the unpublished catalog is discarded and the import repeats.

// ActivateOptions bounds one activation.
type ActivateOptions struct {
	// Window is the hold allowance; each phase checks the time left.
	Window time.Duration
	// AssumeNoOlderWriters skips the process inventory where it cannot run
	// (no /proc). The caller states the reason; it is recorded.
	AssumeNoOlderWriters string
	// Rebuild replaces a selected catalog with a new generation built from
	// surviving folders, archives and the current catalog.
	Rebuild bool
}

// ActivationReport is what activation did, phase by phase.
type ActivationReport struct {
	Root          string            `json:"root"`
	Outcome       string            `json:"outcome"`
	Reason        string            `json:"reason,omitempty"`
	Generation    int64             `json:"generation,omitempty"`
	Catalog       string            `json:"catalog,omitempty"`
	Hold          string            `json:"hold,omitempty"`
	Phases        map[string]string `json:"phases"`
	Import        *ImportReport     `json:"import,omitempty"`
	Compare       *CompareReport    `json:"compare,omitempty"`
	OlderWriters  []string          `json:"older_writers,omitempty"`
	ParkedIndexes []string          `json:"parked_indexes,omitempty"`
}

// legacyServing are the file indexes the catalog replaces. index/keys,
// index/results and session launch locks stay in use under both protocols.
var legacyServing = []string{"index/jobs", "index/running", "index/parked", "index/sessions", "index/session-jobs", "records/worktrees"}

// Activate runs the controlled switch for the current state root.
func Activate(opts ActivateOptions) (ActivationReport, error) {
	root, err := stateRoot()
	if err != nil {
		return ActivationReport{}, err
	}
	rep := ActivationReport{Root: root, Phases: map[string]string{}}
	if opts.Window <= 0 {
		opts.Window = time.Minute
	}
	phase := func(name string, start time.Time) {
		rep.Phases[name] = time.Since(start).Round(time.Millisecond).String()
	}
	refuse := func(reason string) (ActivationReport, error) {
		rep.Outcome, rep.Reason = "refused", reason
		return rep, errors.New(reason)
	}

	start := time.Now()
	current, err := ReadSelection(root)
	if err != nil {
		return refuse(err.Error())
	}
	if opts.Rebuild != current.Catalogued() {
		if opts.Rebuild {
			return refuse("this state root serves files: activate it, there is no catalog to rebuild")
		}
		return refuse("this state root already serves the catalog; use peeragent catalog rebuild")
	}
	older, err := olderWriters(root, opts.AssumeNoOlderWriters)
	rep.OlderWriters = older
	if err != nil {
		return refuse(err.Error())
	}
	if len(older) > 0 {
		return refuse(fmt.Sprintf("%d peeragent process(es) without the catalog protocol may write this root; let them exit", len(older)))
	}
	phase("preflight", start)

	holdStart := time.Now()
	mode, err := TryExclusiveMode(root, 2*time.Second)
	if err != nil {
		rep.Outcome, rep.Reason = "deferred", err.Error()
		return rep, err
	}
	released := false
	release := func() {
		if !released {
			mode.Release()
			released = true
			rep.Hold = time.Since(holdStart).Round(time.Millisecond).String()
		}
	}
	defer release()
	left := func() time.Duration { return opts.Window - time.Since(holdStart) }
	abort := func(dest, reason string) (ActivationReport, error) {
		if dest != "" {
			removeCatalogFiles(dest)
		}
		release()
		rep.Outcome, rep.Reason = "aborted", reason
		return rep, errors.New(reason)
	}

	// Recheck under the hold: the selection and the older writers.
	start = time.Now()
	if again, err := ReadSelection(root); err != nil || again.Generation != current.Generation || again.Protocol != current.Protocol {
		return abort("", "the selection changed before the hold")
	}
	if older, err := olderWriters(root, opts.AssumeNoOlderWriters); err != nil || len(older) > 0 {
		rep.OlderWriters = older
		return abort("", "an older writer appeared before the hold")
	}
	phase("recheck", start)

	gen := current.Generation + 1
	name := catalogFile
	if gen > 1 {
		name = fmt.Sprintf("jobs-%d.sqlite", gen)
	}
	dest := filepath.Join(root, "index", name)
	removeCatalogFiles(dest)
	start = time.Now()
	var seed *Catalog
	if opts.Rebuild {
		if seed, err = OpenCatalogReadOnly(current.CatalogPath()); err != nil {
			return abort("", "open the current catalog: "+err.Error())
		}
	}
	imp, err := ImportCatalog(root, dest, seed)
	if seed != nil {
		seed.Close()
	}
	rep.Import = &imp
	phase("import", start)
	if err != nil {
		return abort(dest, "import: "+err.Error())
	}
	if left() <= 0 {
		return abort(dest, fmt.Sprintf("the import took past the %s window", opts.Window))
	}

	start = time.Now()
	cmp, err := CompareCatalog(dest)
	rep.Compare = &cmp
	phase("compare", start)
	if err != nil {
		return abort(dest, "compare: "+err.Error())
	}
	if !cmp.Match() {
		return abort(dest, "the catalog does not match its sources: "+strings.Join(cmp.Summary(), "; "))
	}
	if left() <= 0 {
		return abort(dest, fmt.Sprintf("the comparison took past the %s window", opts.Window))
	}

	// Verify the closed catalog reopens read-only in WAL at this version.
	start = time.Now()
	ro, err := OpenCatalogReadOnly(dest)
	if err != nil {
		return abort(dest, "verify the closed catalog: "+err.Error())
	}
	ro.Close()
	if err := SyncDir(filepath.Dir(dest)); err != nil {
		return abort(dest, "sync: "+err.Error())
	}
	phase("verify", start)
	if left() <= 0 {
		return abort(dest, fmt.Sprintf("verification took past the %s window", opts.Window))
	}

	start = time.Now()
	sel := Selection{Protocol: ProtocolCatalog, Major: catalogMajor, Generation: gen, Catalog: name, SelectedAt: time.Now().UTC(), Root: root}
	if err := writeSelection(sel); err != nil {
		return abort(dest, "publish the selection: "+err.Error())
	}
	phase("select", start)
	release()
	closeCatalogHandles()
	closeReadHandles()
	rep.Outcome, rep.Generation, rep.Catalog = "selected", gen, dest

	// Park the retired file indexes outside the serving paths, after the
	// hold. Busy cleanup is skipped and reported, never retried in the hold.
	start = time.Now()
	parked := filepath.Join(root, "index", fmt.Sprintf("retired-%d", gen))
	for _, rel := range legacyServing {
		src := filepath.Join(root, filepath.FromSlash(rel))
		if _, err := os.Lstat(src); errors.Is(err, fs.ErrNotExist) {
			continue
		}
		dst := filepath.Join(parked, strings.ReplaceAll(rel, "/", "-"))
		if err := os.MkdirAll(parked, 0o700); err != nil {
			rep.ParkedIndexes = append(rep.ParkedIndexes, rel+": "+err.Error())
			continue
		}
		if err := os.Rename(src, dst); err != nil {
			rep.ParkedIndexes = append(rep.ParkedIndexes, rel+": "+err.Error())
			continue
		}
		rep.ParkedIndexes = append(rep.ParkedIndexes, rel)
	}
	if opts.Rebuild && current.CatalogPath() != dest {
		for _, side := range []string{"", "-wal", "-shm"} {
			src := current.CatalogPath() + side
			if _, err := os.Lstat(src); err == nil {
				_ = os.MkdirAll(parked, 0o700)
				_ = os.Rename(src, filepath.Join(parked, filepath.Base(src)))
			}
		}
	}
	phase("park", start)
	return rep, nil
}

func removeCatalogFiles(path string) {
	for _, side := range []string{"", "-wal", "-shm", "-journal"} {
		_ = os.Remove(path + side)
	}
}

// ProtocolConflicts names retired file indexes that reappeared after
// activation: an older writer wrote them. New admissions refuse until a
// repair reconciles them under exclusion.
func ProtocolConflicts(sel Selection) []string {
	if !sel.Catalogued() {
		return nil
	}
	var out []string
	for _, rel := range legacyServing {
		if _, err := os.Lstat(filepath.Join(sel.Root, filepath.FromSlash(rel))); err == nil {
			out = append(out, rel)
		}
	}
	return out
}

// AdmitLaunch decides, under the shared guard, whether a new start may
// reserve a job: never while maintenance holds the guard (ErrModeBusy),
// never on a catalog root with a protocol conflict.
func AdmitLaunch(sel Selection) error {
	if conflicts := ProtocolConflicts(sel); len(conflicts) > 0 {
		return fmt.Errorf("job store protocol conflict: an older peeragent wrote %s after the catalog was selected; run peeragent catalog status", strings.Join(conflicts, ", "))
	}
	return nil
}

// CompareReport compares catalog membership with the physical sources at
// one cutoff, scope by scope.
type CompareReport struct {
	Scopes          int      `json:"scopes"`
	PhysicalJobs    int      `json:"physical_jobs"`
	MissingInScope  []string `json:"missing_in_scope,omitempty"`
	RunningLegacy   int      `json:"running_legacy"`
	RunningCatalog  int      `json:"running_catalog"`
	RunningMissing  []string `json:"running_missing,omitempty"`
	ParkedLegacy    int      `json:"parked_legacy"`
	ParkedCatalog   int      `json:"parked_catalog"`
	SessionsChecked int      `json:"sessions_checked"`
	SessionsMissing []string `json:"sessions_missing,omitempty"`
}

func (c CompareReport) Match() bool {
	return len(c.MissingInScope) == 0 && len(c.RunningMissing) == 0 && c.ParkedLegacy <= c.ParkedCatalog && len(c.SessionsMissing) == 0
}

func (c CompareReport) Summary() []string {
	var out []string
	if n := len(c.MissingInScope); n > 0 {
		out = append(out, fmt.Sprintf("%d physical job(s) missing from their scope", n))
	}
	if n := len(c.RunningMissing); n > 0 {
		out = append(out, fmt.Sprintf("%d running candidate(s) missing", n))
	}
	if c.ParkedLegacy > c.ParkedCatalog {
		out = append(out, "parked turns missing")
	}
	if n := len(c.SessionsMissing); n > 0 {
		out = append(out, fmt.Sprintf("%d session link(s) missing", n))
	}
	return out
}

// CompareCatalog checks, for every checkout the catalog knows, that each job
// folder found there physically is in the catalog under that scope, and that
// the legacy running, parked and session lists are all represented.
func CompareCatalog(path string) (CompareReport, error) {
	var rep CompareReport
	c, err := OpenCatalogReadOnly(path)
	if err != nil {
		return rep, err
	}
	defer c.Close()
	rows, err := c.Query(CatalogQuery{})
	if err != nil {
		return rep, err
	}
	byScope := map[string]map[string]bool{}
	ids := map[string]CatalogRow{}
	for _, r := range rows {
		ids[r.ID] = r
		for _, k := range []string{r.Checkout, r.CWD} {
			if k == "" {
				continue
			}
			if byScope[k] == nil {
				byScope[k] = map[string]bool{}
			}
			byScope[k][r.ID] = true
		}
	}
	scopes := make([]string, 0, len(byScope))
	for k := range byScope {
		scopes = append(scopes, k)
	}
	sort.Strings(scopes)
	for _, scope := range scopes {
		if _, err := os.Stat(scope); err != nil {
			continue
		}
		rep.Scopes++
		found, err := NewStore(scope).ListIDs()
		if err != nil {
			return rep, fmt.Errorf("list %s: %w", scope, err)
		}
		for _, id := range found {
			rep.PhysicalJobs++
			if !byScope[scope][id] {
				if r, ok := ids[id]; ok && r.CWD != scope && r.Checkout != scope {
					// A job recorded under a nested directory of this
					// checkout lists under its own CWD.
					continue
				}
				rep.MissingInScope = append(rep.MissingInScope, scope+"/"+id)
			}
		}
	}
	root, err := stateRoot()
	if err != nil {
		return rep, err
	}
	index := filepath.Join(root, "index")
	_ = eachIndexFileNamed(filepath.Join(index, "running"), indexFileName, func(name string, _ []byte, _ time.Time) {
		rep.RunningLegacy++
	})
	for _, r := range rows {
		if r.Status == StatusRunning {
			rep.RunningCatalog++
		}
	}
	// Every legacy running marker whose compact entry still says running
	// must be a running catalog row (or settled by newer physical evidence).
	_ = eachIndexFile(filepath.Join(index, "jobs"), func(name string, data []byte, _ time.Time) {
		entry, err := decodeJobIndex(data)
		if err != nil || entry.ID == "" || entry.Status != StatusRunning {
			return
		}
		if r, ok := ids[entry.ID]; !ok || (r.Status != StatusRunning && r.Source != "record") {
			rep.RunningMissing = append(rep.RunningMissing, entry.ID)
		}
	})
	_ = eachIndexFileNamed(filepath.Join(index, "parked"), func(n string) bool { return ValidateID(n) == nil }, func(string, []byte, time.Time) {
		rep.ParkedLegacy++
	})
	var parked int
	_ = c.conn.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM parked`).Scan(&parked)
	rep.ParkedCatalog = parked
	sessionsDir := filepath.Join(index, "session-jobs")
	if folders, err := os.ReadDir(sessionsDir); err == nil {
		links := map[string]bool{}
		rs, err := c.conn.QueryContext(context.Background(), `SELECT session, id FROM session_jobs`)
		if err == nil {
			for rs.Next() {
				var s, id string
				if rs.Scan(&s, &id) == nil {
					if hash, ok := strings.CutPrefix(s, "#"); ok {
						links[hash+"/"+id] = true
					} else {
						links[sha256Hex(s)+"/"+id] = true
					}
				}
			}
			rs.Close()
		}
		for _, f := range folders {
			files, _ := os.ReadDir(filepath.Join(sessionsDir, f.Name()))
			for _, e := range files {
				if ValidateID(e.Name()) != nil {
					continue
				}
				rep.SessionsChecked++
				if !links[f.Name()+"/"+e.Name()] {
					if _, known := ids[e.Name()]; known {
						rep.SessionsMissing = append(rep.SessionsMissing, f.Name()+"/"+e.Name())
					}
				}
			}
		}
	}
	return rep, nil
}
