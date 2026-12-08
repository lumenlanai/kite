package daemon

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/lumenlanai/kite/wire"
)

// 一次性调用的工具面。
//
// 🔴 各家写法逐条真机核实（2026-08-23 本机，claude-code 2.1.241 / codex-cli 0.145.0）。
// 没核实过的写法不许进表——同名参数在各家的取值形态未必一样，位置也未必一样。

func TestHeadlessToolArgsClaudeWritesConfigFile(t *testing.T) {
	injection, ok := headlessToolArgs(
		"claude-code", wire.ToolProfileLead, "/run/user/1000/kite.sock",
		"/opt/kite/kite-daemon", "lead_abc", nil,
	)
	if !ok {
		t.Fatal("claude 有已核实的注入写法，应当装得上")
	}
	defer func() { _ = os.Remove(injection.cleanupPath) }()

	joined := strings.Join(injection.args, " ")
	if !strings.Contains(joined, "--mcp-config") {
		t.Fatalf("claude 走 --mcp-config 文件：%v", injection.args)
	}
	if !strings.Contains(joined, "--strict-mcp-config") {
		t.Fatal("🔴 不加 strict 就会把用户自己配的一堆 MCP 全拉起来：既是上下文膨胀，" +
			"也是一条谁都没审过的副作用通道")
	}
	if injection.cleanupPath == "" {
		t.Fatal("临时文件要交回来给调用方删，不能留在机器上")
	}
	raw, err := os.ReadFile(injection.cleanupPath)
	if err != nil {
		t.Fatalf("读注入配置：%v", err)
	}
	var config struct {
		MCPServers map[string]struct {
			Command string   `json:"command"`
			Args    []string `json:"args"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal(raw, &config); err != nil {
		t.Fatalf("注入配置不是合法 JSON：%v", err)
	}
	kite, found := config.MCPServers[mcpServerName]
	if !found || kite.Command != "/opt/kite/kite-daemon" {
		t.Fatalf("注入的不是本机 daemon 桥：%+v", config.MCPServers)
	}
	bridge := strings.Join(kite.Args, " ")
	// 桥绑的是**这一次调用**，不是会话——一次性调用没有会话（见那条同族的错）。
	if !strings.Contains(bridge, "--call lead_abc") || !strings.Contains(bridge, "--profile lead") {
		t.Fatalf("桥要按调用号 + 工具档绑定：%v", kite.Args)
	}
	if strings.Contains(bridge, "--session") {
		t.Fatal("🔴 一次性调用绑会话号 = 拿会话那套去量它，会话表里永远查不到")
	}
	// 凭据一个字都不该出现在这份配置里。
	if strings.Contains(string(raw), "token") || strings.Contains(string(raw), "KEY") {
		t.Fatalf("注入配置里出现了疑似凭据：%s", raw)
	}
}

func TestHeadlessToolArgsCodexUsesConfigOverride(t *testing.T) {
	applyFixtureDeployment(t)
	injection, ok := headlessToolArgs(
		"codex", wire.ToolProfileLead, "/run/user/1000/kite.sock",
		"/opt/kite/kite-daemon", "lead_xyz", nil,
	)
	if !ok {
		t.Fatal("codex 有已核实的注入写法，应当装得上")
	}
	if injection.cleanupPath != "" {
		t.Error("codex 这条是零落盘的，不该产生临时文件")
	}
	joined := strings.Join(injection.args, " ")
	for _, want := range []string{
		"mcp_servers." + mcpServerName + ".command=", "mcp_servers." + mcpServerName + ".args=",
		"mcp_servers." + mcpServerName + ".startup_timeout_sec=", "mcp_servers." + mcpServerName + ".tool_timeout_sec=",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("缺 %s：%v", want, injection.args)
		}
	}
	// 桥参数进的是 TOML 数组，每个元素各自带引号。
	if !strings.Contains(joined, "'--call','lead_xyz'") ||
		!strings.Contains(joined, "'--profile','lead'") {
		t.Fatalf("桥参数没进 TOML 数组：%v", injection.args)
	}
	if strings.Contains(joined, "'--session'") {
		t.Fatal("🔴 一次性调用绑会话号 = 拿会话那套去量它，会话表里永远查不到")
	}
	// 值必须是 TOML literal string / array（单引号）：Windows 的 npm shim 经 cmd.exe 启动，
	// 裸双引号会被剥掉，数组会退化成一个 string。
	for _, arg := range injection.args {
		if strings.HasPrefix(arg, "mcp_servers.kite.command=") && !strings.Contains(arg, "'") {
			t.Fatalf("command 不是 TOML literal string：%q", arg)
		}
	}
	hub := &wire.AppMCPAccess{Hub: &wire.AppMCPHub{ConnectionID: "hub", Endpoint: "https://mcp.lumenlan.com/mcp"}, Servers: []wire.AppMCPServer{{Name: "robin", Endpoint: "https://robin.lumenlan.com/mcp"}}}
	single, ok := headlessToolArgsKeyed("codex", wire.ToolProfileLead, "/run/kite.sock", "/opt/kite-daemon", "call", "key", hub)
	if !ok || len(appMCPServerDefs(hub, "/opt/kite-daemon", "/run/kite.sock", "call")) != 0 || strings.Contains(strings.Join(single.args, " "), "--endpoint") || strings.Contains(strings.Join(single.args, " "), "mcp_servers.robin.") {
		t.Fatalf("hub injected a product bridge: %+v", single)
	}
	t.Run("product bridge keeps parent edition", checkAppMCPBridgeEntersEditionHandler)
}

// 没有已核实注入写法的家：一个字都不注入，调用照常跑。
//
// 🔴 判据来自 wire 那张共享表——relay 侧的提示词读的是同一张。两边各写一张的下场是
// 「提示词让它用工具、进程里根本没有工具」。
func TestHeadlessToolArgsSkipsUnverifiedVendors(t *testing.T) {
	for _, vendor := range []string{"opencode", "copilot", "qoder", "kimi", "deepseek-harness", "trae"} {
		if _, ok := headlessToolArgs(
			vendor, wire.ToolProfileLead, "/tmp/s.sock", "/opt/kite/kite-daemon", "lead_1", nil,
		); ok {
			t.Errorf("%s 没有已核实的注入写法，不该装工具面", vendor)
		}
	}
	// 缺任何一样运行时参数都不装：装了也连不上，只会让领队看到一个连不上的 server。
	for _, missing := range []struct{ profile, socket, bin, call string }{
		{"", "/tmp/s.sock", "/bin/kite", "lead_1"},
		{wire.ToolProfileLead, "", "/bin/kite", "lead_1"},
		{wire.ToolProfileLead, "/tmp/s.sock", "", "lead_1"},
		{wire.ToolProfileLead, "/tmp/s.sock", "/bin/kite", ""},
	} {
		if _, ok := headlessToolArgs("codex", missing.profile, missing.socket, missing.bin, missing.call, nil); ok {
			t.Errorf("参数不全时不该装：%+v", missing)
		}
	}
	// 未知档不认：只有领队档有已核实的工具集。
	if _, ok := headlessToolArgs(
		"codex", "everything", "/tmp/s.sock", "/opt/kite/kite-daemon", "lead_1", nil,
	); ok {
		t.Error("未知工具档必须拒绝，不能顺手给一套")
	}
}
