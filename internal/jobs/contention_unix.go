//go:build unix

package jobs

import "os"

func replaceFile(oldpath, newpath string) error {
	return os.Rename(oldpath, newpath)
}

// SyncDir persists directory changes after a rename or removal.
func SyncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// ReadFile reads a file another process may replace by rename; on Unix a
// rename never blocks a reader.
func ReadFile(path string) ([]byte, error) { return os.ReadFile(path) }

func openFile(path string) (*os.File, error) { return os.Open(path) }

func lockBusy(err error) bool {
	return os.IsExist(err)
}
