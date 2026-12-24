package daemon

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// TestMCPInjectClaudeConfigFile 验证 claude 注入：生成 --mcp-config <临时文件> + --settings 白名单，
// 文件在系统临时目录（非用户全局 ~/.claude.json）、内容指向 stdio 桥 + socket、**不含任何 key**、且可清理。
func TestMCPInjectClaudeConfigFile(t *testing.T) {
	tty := ttySpecFor("claude-code")
	sock := "/run/user/1000/kite-daemon-mcp-42.sock"
	bin := "/opt/kite/kite-daemon"
	res, err := tty.mcpInjectArgs(sock, bin, "sess-abc")
	if err != nil {
		t.Fatalf("claude 注入失败：%v", err)
	}
	if len(res.args) != 4 || res.args[0] != "--mcp-config" || res.args[2] != "--settings" {
		t.Fatalf("claude 注入参数应为 [--mcp-config <file> --settings <json>]，得 %v", res.args)
	}
	// env 只允许出现超时口径（毫秒），绝不含任何凭据。
	for _, item := range res.env {
		key, _, _ := strings.Cut(item, "=")
		if key != "MCP_TOOL_TIMEOUT" && key != "MCP_TIMEOUT" {
			t.Errorf("claude 注入只应带 MCP 超时环境，得 %v", res.env)
		}
	}
	cfgPath := res.args[1]
	if res.cleanupPath != cfgPath {
		t.Errorf("cleanupPath 应等于临时文件路径，得 %q vs %q", res.cleanupPath, cfgPath)
	}
	// 不污染用户全局：路径必须在系统临时目录、且不是 ~/.claude.json。
	if !strings.HasPrefix(cfgPath, os.TempDir()) {
		t.Errorf("MCP 配置应落系统临时目录（%s），得 %s", os.TempDir(), cfgPath)
	}
	if home, _ := os.UserHomeDir(); home != "" {
		if cfgPath == filepath.Join(home, ".claude.json") {
			t.Errorf("绝不能写用户全局 ~/.claude.json，得 %s", cfgPath)
		}
	}
	data, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("读注入的临时配置失败：%v", err)
	}
	// 验证生成的 mcpServers 项及其启动参数。服务键由 mcpServerName 指定。
	var parsed struct {
		MCPServers map[string]struct {
			Command string   `json:"command"`
			Args    []string `json:"args"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal(data, &parsed); err != nil {
		t.Fatalf("注入配置非合法 JSON：%v（%s）", err, data)
	}
	if len(parsed.MCPServers) != 1 || mcpServerName != "lumenlan" {
		t.Fatalf("expected one lumenlan server: %s", data)
	}
	if strings.Contains(string(data), `"alwaysLoad"`) {
		t.Fatal("tool discovery must keep the CLI's deferred loading behavior")
	}
	var settings map[string]map[string][]string
	want := []string{"search_tools", "load_tools", "get_skill",
		"kite_get_decision", "kite_list_decisions", "kite_list_member_events", "kite_get_dispatch_policy",
		"kite_list_releases", "kite_get_release_gates", "kite_get_release_status", "kite_find_action",
		"kite_get_action_resume_pack", "kite_read_action_doc", "kite_get_memory_overview", "kite_search_memory",
		"kite_list_machines", "kite_check_workspace", "kite_lookup_workspace", "kite_list_workspaces", "kite_check_host", "kite_get_skill"}
	slices.Sort(want)
	if err := json.Unmarshal([]byte(res.args[3]), &settings); err != nil {
		t.Fatal(err)
	}
	allowed := settings["permissions"]["allow"]
	slices.Sort(allowed)
	if !slices.EqualFunc(allowed, want, func(got, name string) bool { return got == "mcp__lumenlan__"+name }) || strings.Contains(res.args[3], "mcp__lumenlan-kite__") {
		t.Fatalf("unexpected auto-allowed tools: %v", allowed)
	}
	kite, ok := parsed.MCPServers[mcpServerName]
	if !ok {
		t.Fatalf("注入配置缺 mcpServers.kite：%s", data)
	}
	if kite.Command != bin {
		t.Errorf("command 应为 daemon bin %q，得 %q", bin, kite.Command)
	}
	wantArgs := []string{"mcp-stdio", "--socket", sock, "--session", "sess-abc"}
	if strings.Join(kite.Args, " ") != strings.Join(wantArgs, " ") {
		t.Errorf("args 应为 %v，得 %v", wantArgs, kite.Args)
	}
	// R5：关掉 Claude 自带定时工具时，deny 与 allow 在同一个 --settings 里；与已有的 deny 合并取并集。
	bridge := []string{"mcp-stdio", "--socket", sock}
	for name, deny := range map[string][]string{"关": nativeTimerTools, "开": nil} {
		inj, err := tty.mcpInjectServers([]mcpServerCommand{{name: mcpServerName, command: bin, args: bridge, denyTools: deny}})
		if err != nil {
			t.Fatal(err)
		}
		merged, err := mergeTUIInjectArgs(inj.args, []string{"--settings", `{"permissions":{"deny":["Bash(rm:*)","ScheduleWakeup"]}}`})
		if err != nil {
			t.Fatal(err)
		}
		var got struct {
			Permissions struct{ Allow, Deny []string }
		}
		if err := json.Unmarshal([]byte(merged[len(merged)-1]), &got); err != nil || len(got.Permissions.Allow) == 0 || !slices.Contains(got.Permissions.Deny, "Bash(rm:*)") ||
			slices.Contains(got.Permissions.Deny, "CronCreate") != (deny != nil) || strings.Count(merged[len(merged)-1], "ScheduleWakeup") != 1 {
			t.Fatalf("定时工具%s：deny 合并不对 %v %v", name, got, err)
		}
		_ = os.Remove(inj.cleanupPath)
	}
	// **绝不注入 key / 覆盖 HOME**：配置里不得出现任何密钥类字段。
	low := strings.ToLower(string(data))
	for _, forbidden := range []string{"api_key", "apikey", "anthropic_api_key", "token", "authorization", "\"env\""} {
		if strings.Contains(low, forbidden) {
			t.Errorf("注入配置不应含敏感字段 %q：%s", forbidden, data)
		}
	}

	// 会话结束清理：删掉临时文件后应不存在。
	if err := os.Remove(res.cleanupPath); err != nil {
		t.Fatalf("清理临时配置失败：%v", err)
	}
	if _, err := os.Stat(cfgPath); !os.IsNotExist(err) {
		t.Errorf("清理后临时配置仍存在：%s", cfgPath)
	}
}

// TestMCPInjectCodexCLIOverride 验证 codex 注入：纯 `-c` 命令行覆盖、零文件落盘（cleanupPath 空、
// 不写 ~/.codex/config.toml），值是安全 TOML 引号化的 command / args。
func TestMCPInjectCodexCLIOverride(t *testing.T) {
	tty := ttySpecFor("codex")
	sock := "/run/user/1000/kite-daemon-mcp-7.sock"
	bin := "/opt/kite/kite-daemon"
	res, err := tty.mcpInjectArgs(sock, bin, "")
	if err != nil {
		t.Fatalf("codex 注入失败：%v", err)
	}
	if res.cleanupPath != "" {
		t.Errorf("codex 注入不落文件，cleanupPath 应空，得 %q", res.cleanupPath)
	}
	// 服务名直接用作 TOML 键。连字符可出现在裸键中。
	if mcpServerName != "lumenlan" || strings.Contains(strings.Join(res.args, " "), "--endpoint") {
		t.Fatal("codex injected a product bridge")
	}
	key := "mcp_servers." + mcpServerName
	want := []string{
		"-c", key + ".command='/opt/kite/kite-daemon'",
		"-c", key + ".args=['mcp-stdio','--socket','/run/user/1000/kite-daemon-mcp-7.sock']",
		"-c", key + ".startup_timeout_sec=" + strconv.Itoa(mcpServerStartupTimeoutSeconds()),
		"-c", key + ".tool_timeout_sec=" + strconv.Itoa(mcpToolTimeoutSeconds()),
	}
	if strings.Join(res.args, "\x00") != strings.Join(want, "\x00") {
		t.Errorf("codex 注入参数错：\n得   %v\n期望 %v", res.args, want)
	}
}

// TestMCPInjectEmptyInputs 验证缺 socket / bin 时不注入（daemon 未起 MCP / 显式关时的降级）。
func TestMCPInjectEmptyInputs(t *testing.T) {
	for _, vendor := range []string{"claude-code", "codex", "opencode", "codebuddy"} {
		tty := ttySpecFor(vendor)
		for _, tc := range []struct{ sock, bin string }{{"", "/bin/k"}, {"/tmp/s.sock", ""}, {"", ""}} {
			res, err := tty.mcpInjectArgs(tc.sock, tc.bin, "sid")
			if err != nil {
				t.Fatalf("空入参不应报错：%v", err)
			}
			if len(res.args) != 0 || len(res.env) != 0 || res.cleanupPath != "" {
				t.Errorf("空入参应不注入，得 args=%v env=%v cleanup=%q（vendor=%s sock=%q bin=%q）",
					res.args, res.env, res.cleanupPath, vendor, tc.sock, tc.bin)
			}
		}
	}
}
