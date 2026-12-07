package relay

import sessiontools "github.com/lumenlanai/kite/mcptools"

func isProjectTool(name string) bool {
	return sessiontools.IsProjectTool(name)
}
