//go:build linux

package selfupdate

import (
	"os"
	"path/filepath"
	"testing"
)

func TestInstanceLockReadOnlyFallback(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "daemon.lock")
	if err := os.WriteFile(path, []byte("old"), 0444); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0700) })
	lock, held, err := TryInstanceLock(dir, "daemon")
	if err != nil || !held {
		t.Fatalf("read-only existing file: held=%v err=%v", held, err)
	}
	lock.Release()
	if _, held, err := TryInstanceLock(dir, "missing"); err == nil || held {
		t.Fatalf("missing: held=%v err=%v", held, err)
	}
}
