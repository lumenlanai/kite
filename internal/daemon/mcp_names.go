package daemon

import sessiontools "github.com/lumenlanai/kite/mcptools"

// MCP 服务名：客户端看到的服务键与 serverInfo.name 都取 sessiontools.ServerName，
// 只剩一处定义。历史上注入过的 `kite` 仍要被认出来——旧会话的配置、插件读回的状态、历史记录里的
// 「mcp__kite__ask_user」都是那个名字写的，改名不改史。
const mcpServerName = sessiontools.ServerName

const (
	// legacyMCPServerName 是旧版注入给各客户端的服务名。
	legacyMCPServerName     = "kite"
	legacyKiteMCPServerName = "lumenlan-kite"
)

func isLegacyMCPServerName(name string) bool {
	return name == legacyMCPServerName || name == legacyKiteMCPServerName
}
