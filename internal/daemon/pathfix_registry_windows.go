//go:build windows

package daemon

import (
	"path/filepath"

	"golang.org/x/sys/windows/registry"
)

// Re-read the current user's and machine's installed PATH on every scan. Never
// read another user's hive or synthesize WSL/GUI installs as native executables.
func currentRegistryPATH() []string {
	var out []string
	for _, location := range []struct {
		root registry.Key
		path string
	}{
		{registry.CURRENT_USER, `Environment`},
		{registry.LOCAL_MACHINE, `SYSTEM\CurrentControlSet\Control\Session Manager\Environment`},
	} {
		key, err := registry.OpenKey(location.root, location.path, registry.QUERY_VALUE)
		if err != nil {
			continue
		}
		value, _, err := key.GetStringValue("Path")
		_ = key.Close()
		if err != nil {
			continue
		}
		if expanded, err := registry.ExpandString(value); err == nil {
			value = expanded
		}
		out = append(out, filepath.SplitList(value)...)
	}
	return out
}
