package daemon

import (
	"os"
	"path/filepath"
)

func identityRetiredPath() string {
	return filepath.Join(filepath.Dir(daemonConfPath()), "identity-retired")
}
func identityRetired() bool { _, err := os.Stat(identityRetiredPath()); return err == nil }
func writeIdentityRetired() error {
	p := identityRetiredPath()
	if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
		return err
	}
	return os.WriteFile(p, []byte(errIdentityRetired.Error()+"\n"), 0600)
}
