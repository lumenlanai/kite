package daemon

import (
	"regexp"
	"strings"

	"github.com/lumenlanai/kite/ext/daemonext"
	"github.com/lumenlanai/kite/wire"
)

// app_mcp.go —— 生态互联「连接云鸢」在 daemon 侧的落地（契约 SSOT）。
//
// 用户在应用里连接 Kite 后，relay 会在 session.start 中附上该账号的连接记录。
// daemon 独立校验连接，再生成智能体的临时 MCP 配置和子进程环境。
//
// 为什么还要在 daemon 再校验一遍：relay 是网络对端，不是本机信任根。daemon 才是真正把命令跑起来、
// 把凭据塞进进程的那一方，凡是「往用户机器上注入什么」的判断都必须在这里独立成立一次。
//
// 承载形态：起一个短命 stdio↔HTTP 桥（`kite-daemon app-mcp-stdio`，实现见 cloud_app_mcp_stdio.go），
// 而不是给各家 agent 写原生 HTTP MCP 配置——桥在运行时从环境读 token，凭据因此不进 argv、不进任何配置文件。

// appMCPMaxServers 单会话连接数上限，与 relay 侧同值（两端各自成立，不互相假设）。
const appMCPMaxServers = 8

var appMCPServerNameRe = regexp.MustCompile(`^[a-z][a-z0-9_-]{1,31}$`)

// validateAppMCPAccess 校验 relay 下发的连接投影，返回归一后的副本。
// 单条不合法只丢弃该条并回报原因，**不整体失败**——一条坏连接不该赔上用户的会话（契约）。
// 返回的 skipped 供调用方给用户一条诚实提示：工具没装上，用户得知道。
func validateAppMCPAccess(access *wire.AppMCPAccess, env map[string]string, invalid string) (*wire.AppMCPAccess, []string) {
	if access == nil {
		return nil, nil
	}
	trustedSuffixes := Deployment().TrustedMCPHostSuffixes
	if access.Hub != nil {
		endpoint, err := daemonext.ValidateAppMCPEndpoint(access.Hub.Endpoint, trustedSuffixes)
		if err != nil || env["LUMENLAN_MCP_TOKEN"] == "" || access.Hub.ConnectionID == "" {
			return nil, []string{invalid}
		}
		return &wire.AppMCPAccess{Hub: &wire.AppMCPHub{ConnectionID: access.Hub.ConnectionID, Endpoint: endpoint}, Preload: append([]string(nil), access.Preload...)}, nil
	}
	if len(access.Servers) == 0 {
		return nil, nil
	}
	out := &wire.AppMCPAccess{Servers: make([]wire.AppMCPServer, 0, len(access.Servers))}
	var skipped []string
	seenName := map[string]struct{}{}
	seenEnv := map[string]struct{}{}
	for _, server := range access.Servers {
		name := strings.TrimSpace(server.Name)
		label := name
		if label == "" {
			label = "(未命名)"
		}
		if !appMCPServerNameRe.MatchString(name) || name == mcpServerName || isLegacyMCPServerName(name) || strings.HasPrefix(name, "lumenlan-") {
			skipped = append(skipped, label+"：工具名不合法或与云鸢自用名冲突")
			continue
		}
		if _, dup := seenName[name]; dup {
			skipped = append(skipped, label+"：同名工具重复")
			continue
		}
		if !daemonext.ValidAppMCPTokenEnv(server.TokenEnv) {
			skipped = append(skipped, label+"：凭据环境变量名不被允许")
			continue
		}
		if env[server.TokenEnv] == "" {
			skipped = append(skipped, label+"：缺少可用凭据")
			continue
		}
		if _, dup := seenEnv[server.TokenEnv]; dup {
			skipped = append(skipped, label+"：与另一项连接抢同一环境变量")
			continue
		}
		endpoint, err := daemonext.ValidateAppMCPEndpoint(server.Endpoint, trustedSuffixes)
		if err != nil {
			skipped = append(skipped, label+"：服务地址不可信")
			continue
		}
		if len(out.Servers) >= appMCPMaxServers {
			skipped = append(skipped, label+"：超出单会话可装载工具数上限")
			continue
		}
		seenName[name] = struct{}{}
		seenEnv[server.TokenEnv] = struct{}{}
		out.Servers = append(out.Servers, wire.AppMCPServer{
			ConnectionID: server.ConnectionID, Name: name, DisplayName: server.DisplayName,
			Endpoint: endpoint, TokenEnv: server.TokenEnv, Tools: server.Tools,
		})
	}
	if len(out.Servers) == 0 {
		return nil, skipped
	}
	return out, skipped
}

// validateAppEnv 过滤 relay 下发的连接凭据：只留形状合法、非保留名的键。
func validateAppEnv(values map[string]string) map[string]string {
	if len(values) == 0 {
		return nil
	}
	out := make(map[string]string, len(values))
	for key, value := range values {
		if !daemonext.ValidAppMCPTokenEnv(key) {
			continue
		}
		if value == "" || len(value) > 8192 || strings.ContainsRune(value, '\x00') {
			continue
		}
		out[key] = value
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// narrowAppEnvToAcceptedServers 把凭据收窄到**校验活下来的那些 server** 上。
//
// 修真栈活体逮到的漏洞：一条连接的端点被判为不可信而丢弃后，它的 token 仍然进了 agent 的
// 进程环境。拒绝这条连接的全部意义就是不把任何东西交给这一方，结果凭据照样递了出去——
// 而 agent 完全可以拿它去打那个端点。**丢弃 server 必须连它的凭据一起丢**。
//
// 例外是「没有工具面」的会话（shell）：relay 明确只下发凭据、不下发 server（契约 ——裸 shell
// 没有工具面，但用户在里面手跑 agent 时要能取到 token）。这种情况下没有「活下来的 server」可依据，
// 保留全部已通过形状校验的键。判据是 accessProvided：relay 到底有没有打算给这个会话装工具面。
func narrowAppEnvToAcceptedServers(env map[string]string, accepted *wire.AppMCPAccess, accessProvided bool) map[string]string {
	if len(env) == 0 || !accessProvided {
		return env
	}
	keep := map[string]struct{}{}
	if accepted != nil {
		if accepted.Hub != nil {
			keep["LUMENLAN_MCP_TOKEN"] = struct{}{}
		}
		for _, server := range accepted.Servers {
			keep[server.TokenEnv] = struct{}{}
		}
	}
	out := make(map[string]string, len(keep))
	for key, value := range env {
		if _, ok := keep[key]; ok {
			out[key] = value
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// appMCPCommands 把已校验的连接投影拼成各家 agent 的临时 MCP server 定义。
// 每个连接起一个 `kite-daemon app-mcp-stdio --endpoint … --token-env …` 短命桥：
// 桥在运行时从自己的进程环境读 token，故 token 不进 argv、不进临时配置文件。
func appMCPCommands(access *wire.AppMCPAccess, daemonBin string) ([]mcpServerCommand, error) {
	if access == nil || access.Hub != nil || len(access.Servers) == 0 || daemonBin == "" {
		return nil, nil
	}
	// 受限网络里配过桥专用代理时，把它写进每条 server 定义：各家 MCP 客户端并不一致地把父进程
	// 的任意环境变量传给它 spawn 的桥，只靠继承会让代理在部分 agent 上悄悄失效。
	// 版别同样显式传给子桥；token 仍然按名继承。
	proxyRaw := daemonext.MCPBridgeProxyFromEnv()
	if proxyRaw != "" {
		if _, err := daemonext.ParseMCPBridgeProxy(proxyRaw); err != nil {
			return nil, err
		}
	}
	out := make([]mcpServerCommand, 0, len(access.Servers))
	for _, server := range access.Servers {
		serverEnv := map[string]string{daemonEditionEnv: string(configuredDaemonEdition())}
		if proxyRaw != "" {
			serverEnv[daemonext.MCPBridgeProxyEnv] = proxyRaw
		}
		out = append(out, mcpServerCommand{
			name:    server.Name,
			command: daemonBin,
			args:    []string{"app-mcp-stdio", "--endpoint", server.Endpoint, "--token-env", server.TokenEnv},
			env:     serverEnv,
			envVars: []string{server.TokenEnv},
			// 故意不设 enabledTools / approvalMode：这是**用户自己的交互会话**，工具该不该调
			// 由用户当场按各家 agent 的原生权限流决定。预放行是委托任务（无人值守）才需要的妥协。
		})
	}
	return out, nil
}
