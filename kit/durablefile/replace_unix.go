//go:build !windows

package durablefile

import "os"

func Replace(from, to string) error {
	return os.Rename(from, to)
}

func SyncDirectory(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	syncErr := dir.Sync()
	closeErr := dir.Close()
	if syncErr != nil {
		return syncErr
	}
	return closeErr
}
