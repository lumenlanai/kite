package daemon

import (
	"errors"
	"io"
	"os"
	"os/user"
	"path/filepath"
	"testing"
)

func TestEnableLingerQuietWhenEnabled(t *testing.T) {
	if u, err := user.Current(); err != nil || u.Username == "" {
		t.Fatalf("current user unavailable: %v", err)
	}
	flag := filepath.Join(t.TempDir(), "linger-flag")
	if err := os.WriteFile(flag, nil, 0600); err != nil {
		t.Fatal(err)
	}
	path, run := lingerFlagPath, runEnableLinger
	t.Cleanup(func() { lingerFlagPath, runEnableLinger = path, run })
	lingerFlagPath = func(string) string { return flag }
	calls := 0
	runEnableLinger = func(string) ([]byte, error) {
		calls++
		return nil, errors.New("loginctl should not run")
	}
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	previous := os.Stderr
	os.Stderr = w
	enableLingerBestEffort()
	os.Stderr = previous
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	out, err := io.ReadAll(r)
	if calls != 0 || len(out) != 0 || err != nil {
		t.Fatalf("linger check ran loginctl %d times, stderr=%q, read error=%v", calls, out, err)
	}
}
