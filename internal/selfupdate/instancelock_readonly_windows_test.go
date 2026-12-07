//go:build windows

package selfupdate

import (
	"os"
	"path/filepath"
	"testing"
)

func TestInstanceLockReadOnlyFallbackWindows(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "daemon.lock")
	if err := os.WriteFile(path, []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0444); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(path, 0600) })
	lock, held, err := TryInstanceLock(dir, "daemon")
	if err != nil || !held {
		t.Fatalf("read-only existing file: held=%v err=%v", held, err)
	}
	lock.Release()
}
