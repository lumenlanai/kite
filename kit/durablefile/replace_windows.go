//go:build windows

package durablefile

import "golang.org/x/sys/windows"

func Replace(from, to string) error {
	fromUTF16, err := windows.UTF16PtrFromString(from)
	if err != nil {
		return err
	}
	toUTF16, err := windows.UTF16PtrFromString(to)
	if err != nil {
		return err
	}
	return windows.MoveFileEx(fromUTF16, toUTF16,
		windows.MOVEFILE_REPLACE_EXISTING|windows.MOVEFILE_WRITE_THROUGH)
}

// MoveFileEx(MOVEFILE_WRITE_THROUGH) waits for the replacement to reach disk. Windows does not
// expose a portable directory fsync handle equivalent to Unix, so there is no second operation.
func SyncDirectory(string) error { return nil }
