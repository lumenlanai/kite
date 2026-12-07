package daemon

import (
	"encoding/json"
	"os"
	"strconv"
	"strings"

	"github.com/lumenlanai/kite/wire"
)

// headless_tools.go —— 一次性调用的工具面注入。
//
// 🔴 它解决的是**渐进式披露**：领队要知道的事实（机群里有哪些机器、那台是什么平台、
// 某个目录在不在它上面、某个项目记在哪儿）全都是按需才需要的。预先摊进提示词，
// 领队每拟一次计划都要为并不需要的信息付上下文，而真要核实的那一台反而是过时快照；
// 给它一套查询工具，它要用时问一句，答案还是最新的。
//
// 🔴 与 PTY 那条注入路（ttySpec.mcpInjectServers）**分开写**，因为两者的形态与判据都不同：
// 那条是会话作用域、按 sessionID 绑定、带一整套行动工具；这条是调用作用域、按 reqID 绑定、
// 只有查询工具。共用一个函数会让两边的边界互相渗透——本仓的做法是各挂一张表。
//
// 各家写法逐条真机核实（2026-08-23 本机，见 wire.HeadlessToolsSupported 的注释）。
// 没核实的家一个字都不注入：调用照常跑，只是没有工具面。

type headlessToolShape uint8

const (
	headlessToolsClaude headlessToolShape = iota + 1
	headlessToolsCodex
)

// headlessToolInjection 是一次注入的产物：追加到 argv 前段的参数，以及调用结束要删的临时文件。
type headlessToolInjection struct {
	args        []string
	cleanupPath string
	// env 要追加进这次调用的 agent 进程环境（会话身份密钥，牵线 SEC-MCPID）：claude 的桥直接继承，codex 的桥按名继承。
	env []string
}

// headlessToolArgsKeyed 同 headlessToolArgs，另带这次调用的身份密钥（牵线 SEC-MCPID）：
// 桥 hello 里的 `hl_…` 同样要出示密钥，daemon 才认「这是哪一次调用在问」。
// 密钥只进 agent 进程环境，由桥继承，不写临时配置、绝不进 argv。空 = 不带密钥（仅测试用）。
func headlessToolArgsKeyed(
	vendor, profile, socketPath, daemonBin, callID, sessionKey string,
	appMCP *wire.AppMCPAccess,
) (headlessToolInjection, bool) {
	if profile == "" || socketPath == "" || daemonBin == "" || callID == "" {
		return headlessToolInjection{}, false
	}
	spec := agentRows[wire.VendorOf(vendor)].headless
	if !wire.ValidToolProfile(profile) || spec == nil {
		return headlessToolInjection{}, false
	}
	bridgeArgs := []string{
		"mcp-stdio", "--socket", socketPath, "--call", callID, "--profile", profile,
	}
	switch spec.toolArgs {
	case headlessToolsClaude:
		// 临时 --mcp-config 文件：只含命令与参数，不含任何凭据；系统临时目录、0600，
		// 身份密钥只经 injection.env 交给 claude，kite / app 桥继承父进程环境。
		// **不写用户全局、不落工作区**。调用结束由调用方按 cleanupPath 删。
		//
		// 配 --strict-mcp-config：只装这一个 server。领队不该顺带把用户自己配的一堆 MCP
		// 全拉起来——那既是上下文膨胀，也是一条谁都没审过的副作用通道。
		kiteEntry := map[string]any{"command": daemonBin, "args": bridgeArgs}
		servers := map[string]any{mcpServerName: kiteEntry}
		// 生态连接：领队要读项目管理应用 / 文档应用这些真源，就得真有那套工具。
		// 每条连接同样起一个 `app-mcp-stdio` 短命桥，token 走进程环境按名读取——
		// **不进 argv、不进这个临时配置文件**，与 PTY 那条同一口径。
		for _, server := range appMCPServerDefs(appMCP, daemonBin, socketPath, callID) {
			entry := map[string]any{
				"command": server.command, "args": server.args,
				"env": map[string]string{daemonEditionEnv: string(configuredDaemonEdition())},
			}
			servers[server.name] = entry
		}
		config := map[string]any{"mcpServers": servers}
		data, err := json.Marshal(config)
		if err != nil {
			return headlessToolInjection{}, false
		}
		file, err := os.CreateTemp("", "kite-headless-mcp-*.json")
		if err != nil {
			return headlessToolInjection{}, false
		}
		path := file.Name()
		if _, err := file.Write(data); err != nil {
			_ = file.Close()
			_ = os.Remove(path)
			return headlessToolInjection{}, false
		}
		if err := file.Close(); err != nil {
			_ = os.Remove(path)
			return headlessToolInjection{}, false
		}
		injection := headlessToolInjection{
			args:        []string{"--strict-mcp-config", "--mcp-config", path},
			cleanupPath: path,
		}
		if sessionKey != "" {
			injection.env = []string{mcpSessionKeyEnv + "=" + sessionKey}
		}
		return injection, true
	case headlessToolsCodex:
		// 零落盘：值按 TOML 解析，用 literal string / literal array（与 PTY 那条同一组
		// 引用工具，Windows shim 会剥裸双引号，见 tomlLiteralString 的注释）。
		//
		// 🔴 这些 `-c` 必须落在 **exec 子命令之前**：codex 0.144.6+ 接受 exec 之后的 -c，
		// 却不会把 mcp_servers.* 应用到那次会话上——工具静默消失（proc_remote_exec.go 已记）。
		// 调用方按「前置到 argvTail 之前」的既有姿势拼接，天然满足。
		command, err := tomlLiteralString(daemonBin)
		if err != nil {
			return headlessToolInjection{}, false
		}
		args, err := tomlLiteralArray(bridgeArgs)
		if err != nil {
			return headlessToolInjection{}, false
		}
		key := "mcp_servers." + mcpServerName + "."
		out := []string{
			"-c", key + "command=" + command,
			"-c", key + "args=" + args,
			// 出厂的工具超时比一次跨机查询短，不给就会在慢一点的查询上判超时。
			"-c", key + "startup_timeout_sec=" + strconv.Itoa(mcpServerStartupTimeoutSeconds()),
			"-c", key + "tool_timeout_sec=" + strconv.Itoa(mcpToolTimeoutSeconds()),
		}
		injection := headlessToolInjection{}
		if sessionKey != "" {
			// codex 不把自己的环境整份传给 MCP 子进程：按名继承，值随 agent 进程环境走，不进 argv。
			out = append(out, "-c", key+"env_vars=['"+mcpSessionKeyEnv+"']")
			injection.env = []string{mcpSessionKeyEnv + "=" + sessionKey}
		}
		for _, server := range appMCPServerDefs(appMCP, daemonBin, socketPath, callID) {
			serverArgs, argsErr := tomlLiteralArray(server.args)
			if argsErr != nil {
				// 拼不出来就**跳过这一条**，不因为一条连接坏掉让整次调用失败：
				// 少一套工具是降级，调用照常跑（与 PTY 那条同一取舍）。
				continue
			}
			prefix := "mcp_servers." + server.name + "."
			out = append(out,
				"-c", prefix+"command="+command,
				"-c", prefix+"args="+serverArgs,
				"-c", prefix+"env."+daemonEditionEnv+"='"+string(configuredDaemonEdition())+"'",
				"-c", prefix+"startup_timeout_sec="+strconv.Itoa(mcpServerStartupTimeoutSeconds()),
				"-c", prefix+"tool_timeout_sec="+strconv.Itoa(mcpToolTimeoutSeconds()),
			)
			if sessionKey != "" {
				out = append(out, "-c", prefix+"env_vars=['"+mcpSessionKeyEnv+"']")
			}
		}
		injection.args = out
		return injection, true
	}
	return headlessToolInjection{}, false
}

// headlessAppServerDef 是一条生态连接在一次性调用里的桥定义。
type headlessAppServerDef struct {
	name    string
	command string
	args    []string
}

// appMCPServerDefs 把已校验的连接投影拼成一次性调用要挂的桥定义。
//
// 与 PTY 那条（appMCPCommands）同一形态：`app-mcp-stdio --endpoint … --token-env …`，
// token 由桥自己从进程环境按名读取。这里**刻意不做二次校验**——端点可信性、token 变量名
// 合法性、单会话连接数上限都在 relay 侧判过了（appMCPForSession），
// daemon 再判一遍只会长出第二套判据，两套迟早会漂。
//
// 🔴 一次性调用这条路**不再靠环境传凭据**。
//
// 原本给 `--token-env`，指望 agent 起 MCP server 子进程时把环境传下去。
// 2026-08-26 实测：claude 传，**codex 不传**——同一个桥、同一份配置、同一个端点，
// claude 拿到验收应用的工具，codex 答「没有」，而且全链路一声不吭。
//
// 改走 `--socket` + `--call` + `--server`：桥启动时向 daemon 要凭据，
// 与 kite 自己那条桥同一条通道（真机门已证明它在 codex 下可用）。
// 凭据因此不进 argv、不进临时配置文件、也不进 agent 进程环境。
func appMCPServerDefs(
	access *wire.AppMCPAccess, daemonBin, socketPath, callID string,
) []headlessAppServerDef {
	if access == nil || access.Hub != nil || len(access.Servers) == 0 || daemonBin == "" {
		return nil
	}
	out := make([]headlessAppServerDef, 0, len(access.Servers))
	for _, server := range access.Servers {
		name := strings.TrimSpace(server.Name)
		// 名字要能当 TOML key 与 JSON 键用，且不能占了 kite 自己那把交椅。
		if name == "" || name == mcpServerName || isLegacyMCPServerName(name) || !validHeadlessAppServerName(name) {
			continue
		}
		args := []string{"app-mcp-stdio", "--endpoint", server.Endpoint}
		if socketPath != "" && callID != "" {
			args = append(args, "--socket", socketPath, "--call", callID, "--server", name)
		} else {
			// 取不到本机通道时退回环境那条路：它在 claude 上是好的，
			// 总比什么都不给强——但桥拿不到凭据时会明说，不再静默。
			args = append(args, "--token-env", server.TokenEnv)
		}
		out = append(out, headlessAppServerDef{name: name, command: daemonBin, args: args})
	}
	return out
}

// validHeadlessAppServerName 只放行 [a-z0-9_-]：codex 那侧要把它拼进 `-c mcp_servers.<name>.*`，
// 一个点或空格就会把配置键拼歪，而歪掉的表现是工具**静默消失**，不是报错。
func validHeadlessAppServerName(name string) bool {
	if len(name) > 64 {
		return false
	}
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '_', r == '-':
		default:
			return false
		}
	}
	return true
}
