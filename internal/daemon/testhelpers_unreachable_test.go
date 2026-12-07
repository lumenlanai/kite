package daemon

import (
	"github.com/lumenlanai/kite/wire"
)

// 下列函数/方法在生产路径不可达（deadcode 三平台交集），但测试用它们搭场景或当便捷入口。
// 从生产文件挪到这里：生产二进制不再带它们，测试保持原样。生产代码请用各自注释里指向的实现。

// headlessToolArgs 是不带会话密钥的 headlessToolArgsKeyed（生产全部走带密钥版）。
func headlessToolArgs(
	vendor, profile, socketPath, daemonBin, callID string,
	appMCP *wire.AppMCPAccess,
) (headlessToolInjection, bool) {
	return headlessToolArgsKeyed(vendor, profile, socketPath, daemonBin, callID, "", appMCP)
}

func applyHeadlessSchemaArgs(vendor string, argv, schemaArgs []string) ([]string, bool) {
	return placeHeadlessArgs(vendor, headlessArgSchema, argv, schemaArgs, headlessPlaceSuffix)
}

// mcpInjectArgs 为「指向本机 socket 的 kite MCP server」生成注入参数；生产直接用 mcpInjectServers。
func (s ttySpec) mcpInjectArgs(socketPath, daemonBin, sessionID string) (mcpArgsResult, error) {
	if socketPath == "" || daemonBin == "" {
		return mcpArgsResult{}, nil
	}
	bridgeArgs := []string{"mcp-stdio", "--socket", socketPath}
	if sessionID != "" {
		bridgeArgs = append(bridgeArgs, "--session", sessionID)
	}
	return s.mcpInjectServers([]mcpServerCommand{{name: mcpServerName, command: daemonBin, args: bridgeArgs}})
}
