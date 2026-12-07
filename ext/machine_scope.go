package ext

import (
	"strings"

	"github.com/lumenlanai/kite/kit/workspacepath"
)

// AllowsWorkspace checks the workspace against the permitted directory roots.
func (s MachineScope) AllowsWorkspace(root string) bool {
	// An unrestricted scope lets the daemon expand legacy home-relative paths.
	if len(s.Workspaces) == 0 {
		root = strings.TrimSpace(root)
		return root != "" && !strings.ContainsAny(root, "\x00\r\n")
	}
	workspace, ok := workspacepath.Clean(root)
	if !ok {
		return false
	}
	for _, allowed := range s.Workspaces {
		prefix, valid := workspacepath.Clean(allowed)
		if valid && workspacepath.Contains(prefix, workspace) {
			return true
		}
	}
	return false
}
