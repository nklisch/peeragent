package jobs

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

// A state root serves exactly one job index protocol at a time. An unmarked
// root serves the legacy file indexes (index/jobs, running, parked, sessions,
// session-jobs, records/worktrees). A root selected for the catalog serves
// index/jobs.sqlite instead. Selection happens only through an explicit,
// exclusive activation (`peeragent catalog activate`); nothing selects it on a
// read path or on first use.
//
// Every compatible writer takes the per-root mode guard shared, reads the
// selection under it and publishes under that one selection; activation takes
// the guard exclusively and never waits behind a writer. Older binaries know
// nothing of the guard, which is why activation refuses while they may run.
type Protocol string

const (
	ProtocolFile    Protocol = "file"
	ProtocolCatalog Protocol = "catalog"
)

// ProtocolMarker is embedded in every binary that honors the mode guard.
// Activation reads running executables for it and refuses while a peeragent
// process without it may still write.
const ProtocolMarker = "peeragent-job-protocol:catalog-1"

// Selection is the protocol a state root serves.
type Selection struct {
	Protocol   Protocol  `json:"protocol"`
	Major      int       `json:"major,omitempty"`
	Generation int64     `json:"generation,omitempty"`
	Catalog    string    `json:"catalog,omitempty"`
	SelectedAt time.Time `json:"selected_at,omitempty"`
	// Root is the state root the selection was read from.
	Root string `json:"-"`
	// Unguarded marks a selection read without the mode guard because the
	// guard could not be opened (a sandboxed process); such a process cannot
	// write the shared indexes either.
	Unguarded bool  `json:"-"`
	guardErr  error `json:"-"`
}

// CatalogPath is the selected catalog's absolute path.
func (s Selection) CatalogPath() string {
	name := s.Catalog
	if name == "" {
		name = catalogFile
	}
	return filepath.Join(s.Root, "index", name)
}

func (s Selection) Catalogued() bool { return s.Protocol == ProtocolCatalog }

const catalogFile = "jobs.sqlite"

func selectionPath(root string) string { return filepath.Join(root, "index", "protocol.json") }
func modeGuardPath(root string) string { return filepath.Join(root, "index", "protocol.lock") }

// ErrSelectionUnreadable is a state root whose selection exists but cannot be
// read: it needs `peeragent catalog repair`, never a silent fallback to files.
var ErrSelectionUnreadable = errors.New("job index protocol selection unreadable; run peeragent catalog status")

// ReadSelection reads a root's selection without the guard: listings use it
// and compare it again after reading.
func ReadSelection(root string) (Selection, error) {
	data, err := ReadFile(selectionPath(root))
	if errors.Is(err, fs.ErrNotExist) {
		return Selection{Protocol: ProtocolFile, Root: root}, nil
	}
	if err != nil {
		return Selection{Root: root}, fmt.Errorf("%w: %w", ErrSelectionUnreadable, err)
	}
	var sel Selection
	if err := json.Unmarshal(data, &sel); err != nil {
		return Selection{Root: root}, fmt.Errorf("%w: %v", ErrSelectionUnreadable, err)
	}
	sel.Root = root
	switch sel.Protocol {
	case ProtocolFile:
	case ProtocolCatalog:
		if sel.Major != catalogMajor {
			return sel, fmt.Errorf("job catalog major %d selected; this peeragent writes major %d: use a matching binary", sel.Major, catalogMajor)
		}
	default:
		return sel, fmt.Errorf("%w: unknown protocol %q", ErrSelectionUnreadable, sel.Protocol)
	}
	return sel, nil
}

// CurrentSelection reads the selection of the user's state root.
func CurrentSelection() (Selection, error) {
	root, err := stateRoot()
	if err != nil {
		return Selection{}, err
	}
	return ReadSelection(root)
}

// writeSelection durably replaces the selection; the prior one stays until the
// rename succeeds.
func writeSelection(sel Selection) error {
	data, err := json.MarshalIndent(sel, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(sel.Root, "index"), 0o700); err != nil {
		return err
	}
	return WritePrivateFile(selectionPath(sel.Root), append(data, '\n'))
}

// ErrModeBusy is the mode guard held exclusively by catalog maintenance. It is
// an ErrLockBusy, so a blocking job lock waits it out and a bounded one
// returns a retry notice.
var ErrModeBusy error = modeBusy{}

type modeBusy struct{}

func (modeBusy) Error() string {
	return "the job store is held by catalog maintenance (peeragent catalog); retry in a minute"
}
func (modeBusy) Is(target error) bool { return target == ErrLockBusy }

// heldMode is this process's shared hold on the mode guard: nested writes in
// one process reuse the selection read when the first of them acquired it.
type heldMode struct {
	file  *os.File
	sel   Selection
	count int
}

var (
	modeMu   sync.Mutex
	modeHold *heldMode
)

// modeWait bounds a shared acquisition behind an exclusive holder, as a job
// lock bounds its wait.
var modeWait = jobLockTimeout

// WithMode runs fn holding the mode guard shared and passes the selection it
// read. Within one process nested calls share one hold and one selection.
func WithMode(fn func(Selection) error) error {
	sel, release, err := acquireMode(modeWait)
	if err != nil {
		return err
	}
	defer release()
	return fn(sel)
}

// HeldSelection is the selection of a hold this process already has.
func HeldSelection() (Selection, bool) {
	modeMu.Lock()
	defer modeMu.Unlock()
	if modeHold == nil {
		return Selection{}, false
	}
	return modeHold.sel, true
}

func acquireMode(wait time.Duration) (Selection, func(), error) {
	modeMu.Lock()
	if modeHold != nil {
		modeHold.count++
		sel := modeHold.sel
		modeMu.Unlock()
		return sel, releaseMode, nil
	}
	modeMu.Unlock()
	root, err := stateRoot()
	if err != nil {
		// No state root holds no shared index to protect.
		return Selection{Protocol: ProtocolFile, Unguarded: true}, func() {}, nil
	}
	file, err := openModeGuard(root)
	if err != nil {
		// A process that cannot open the guard (a sandbox, a state root that
		// is not a usable directory) cannot write the shared indexes either:
		// its job files still work, and each index publication fails as
		// before with an index warning. A catalog publication refuses
		// outright (publish), since it could race an activation.
		sel, selErr := ReadSelection(root)
		if selErr != nil && (errors.Is(selErr, syscall.ENOTDIR) || errors.Is(selErr, fs.ErrNotExist)) {
			sel, selErr = Selection{Protocol: ProtocolFile, Root: root}, nil
		}
		if selErr != nil {
			return Selection{}, nil, fmt.Errorf("open job store mode guard: %v; %w", err, selErr)
		}
		sel.Unguarded = true
		sel.guardErr = err
		return sel, func() {}, nil
	}
	deadline := time.Now().Add(wait)
	for {
		ok, err := tryLockShared(file)
		if err != nil {
			file.Close()
			return Selection{}, nil, err
		}
		if ok {
			break
		}
		if time.Now().After(deadline) {
			file.Close()
			return Selection{}, nil, ErrModeBusy
		}
		time.Sleep(10 * time.Millisecond)
	}
	sel, err := ReadSelection(root)
	if err != nil {
		file.Close()
		return Selection{}, nil, err
	}
	modeMu.Lock()
	if modeHold != nil {
		// Another goroutine acquired meanwhile: share its hold.
		modeHold.count++
		sel = modeHold.sel
		modeMu.Unlock()
		file.Close()
		return sel, releaseMode, nil
	}
	modeHold = &heldMode{file: file, sel: sel, count: 1}
	modeMu.Unlock()
	return sel, releaseMode, nil
}

func releaseMode() {
	modeMu.Lock()
	defer modeMu.Unlock()
	if modeHold == nil {
		return
	}
	modeHold.count--
	if modeHold.count == 0 {
		modeHold.file.Close()
		modeHold = nil
	}
}

func openModeGuard(root string) (*os.File, error) {
	path := modeGuardPath(root)
	file, err := os.OpenFile(path, os.O_RDWR, 0)
	if errors.Is(err, fs.ErrNotExist) {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return nil, err
		}
		file, err = os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	}
	if err != nil && sandboxDenied(err) {
		// Read access suffices for a shared lock.
		if ro, roErr := os.Open(path); roErr == nil {
			return ro, nil
		}
	}
	return file, err
}

func sandboxDenied(err error) bool {
	return errors.Is(err, fs.ErrPermission) || errors.Is(err, syscall.EROFS)
}

// ExclusiveMode is catalog maintenance's exclusive hold on a root's guard.
type ExclusiveMode struct {
	file *os.File
	Root string
}

// TryExclusiveMode takes the guard exclusively without queueing behind any
// writer: it retries a nonblocking attempt until within, then reports busy.
func TryExclusiveMode(root string, within time.Duration) (*ExclusiveMode, error) {
	file, err := openModeGuard(root)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(within)
	for {
		ok, err := tryLockFile(file)
		if err != nil {
			file.Close()
			return nil, err
		}
		if ok {
			return &ExclusiveMode{file: file, Root: root}, nil
		}
		if time.Now().After(deadline) {
			file.Close()
			return nil, fmt.Errorf("the job store's mode guard is busy with writers; deferred")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (m *ExclusiveMode) Release() {
	if m != nil && m.file != nil {
		m.file.Close()
		m.file = nil
	}
}

// StateRoot is the state root this process uses (PEERAGENT_STATE_DIR or the
// user cache directory).
func StateRoot() (string, error) { return stateRoot() }
