package jobs

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

// Every job critical section writes a fresh revision into its kernel guard
// file, at offset one because Windows locks byte zero. A lock-free observer
// reads revision and owner, reads the facts, then reads both again: an
// unchanged revision with no owner in between means no compatible writer
// mutated the files while it read. A read alone never changes the revision.
// Older binaries write no revision, which is why the observation also checks
// the record's identity.
const revisionLen = 16

func writeRevision(guard *os.File) error {
	var raw [revisionLen / 2]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return err
	}
	var buf [revisionLen]byte
	hex.Encode(buf[:], raw[:])
	_, err := guard.WriteAt(buf[:], 1)
	return err
}

// JobRevision is a job folder's revision and the owner file's content: the
// owner is empty when no writer holds the job.
type JobRevision struct {
	Revision string
	Owner    string
}

// ReadJobRevision reads a job folder's revision and owner without locking.
// A missing guard is an empty revision (a job no compatible writer touched).
func ReadJobRevision(dir string) (JobRevision, error) {
	return readRevision(filepath.Join(dir, "lock"))
}

func readRevision(lockPath string) (JobRevision, error) {
	var rev JobRevision
	f, err := openFile(lockPath + ".guard")
	if err == nil {
		var buf [revisionLen]byte
		n, readErr := f.ReadAt(buf[:], 1)
		f.Close()
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return rev, readErr
		}
		rev.Revision = string(buf[:n])
	} else if !errors.Is(err, fs.ErrNotExist) {
		return rev, err
	}
	owner, err := ReadFile(lockPath)
	if err == nil {
		rev.Owner = string(owner)
		if rev.Owner == "" {
			rev.Owner = "\x00empty"
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return rev, err
	}
	return rev, nil
}
