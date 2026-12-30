package daemon

import (
	"testing"

	sessiontools "github.com/lumenlanai/kite/mcptools"
)

func TestL4DaemonNotifyToolsSurface(t *testing.T) {
	server := newMCPServer(nil, nil)
	has := func(tools []mcpTool, name string) bool {
		for _, tool := range tools {
			if tool.Name == name {
				return true
			}
		}
		return false
	}
	for _, name := range []string{sessiontools.ListNotifyChannels, sessiontools.SetNotifySubscription} {
		if !has(server.tools(), name) || !has(server.botProfileTools(), name) || !sessiontools.BotToolAllowlist[name] || !sessiontools.RelayOptionalTool(name) {
			t.Fatalf("daemon notify surface missing %s", name)
		}
	}
}
