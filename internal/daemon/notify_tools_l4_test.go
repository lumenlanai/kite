package daemon

import (
	"testing"

	sessiontools "github.com/lumenlanai/kite/mcptools"
)

func TestL4NotifyToolsDaemonSurface(t *testing.T) {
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
		if !has(server.tools(), name) {
			t.Fatalf("default MCP tools missing %s", name)
		}
		if !has(server.botProfileTools(), name) {
			t.Fatalf("bot profile tools missing %s", name)
		}
		if !sessiontools.BotToolAllowlist[name] {
			t.Fatalf("bot tool allowlist missing %s", name)
		}
		if !sessiontools.IsNotifyTool(name) {
			t.Fatalf("IsNotifyTool(%q) = false", name)
		}
	}
}
