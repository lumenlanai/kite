package daemon

import (
	"os"
	"strings"
	"testing"

	"github.com/lumenlanai/kite/wire"
)

// 牵线 SEC-MCPID：本机 MCP 会话身份不可在同机伪造。

// 一次性调用（领队 / 行动执行体）同样带密钥：只进进程环境，claude 继承、codex 按名继承。
func TestHeadlessToolArgsCarrySessionKeyOutsideArgv(t *testing.T) {
	const key = "headless-secret-key-0123456789abcdefghijklmnop"
	claude, ok := headlessToolArgsKeyed("claude-code", wire.ToolProfileLead, "/run/x/m.sock", "/usr/bin/kite-daemon", "hl_call1", key, nil)
	if !ok {
		t.Fatal("claude 应能注入")
	}
	defer os.Remove(claude.cleanupPath)
	if strings.Contains(strings.Join(claude.args, "\x00"), key) {
		t.Fatalf("密钥不得进 claude 的 argv：%v", claude.args)
	}
	data, err := os.ReadFile(claude.cleanupPath)
	if err != nil {
		t.Fatalf("读 claude 临时配置：%v", err)
	}
	if strings.Contains(string(data), key) || strings.Contains(string(data), mcpSessionKeyEnv) {
		t.Error("claude 临时配置不得包含会话密钥值或变量名")
	}
	if st, _ := os.Stat(claude.cleanupPath); st.Mode().Perm() != 0o600 {
		t.Fatalf("临时配置必须 0600，得 %v", st.Mode().Perm())
	}
	if len(claude.env) != 1 || claude.env[0] != mcpSessionKeyEnv+"="+key {
		t.Fatalf("claude 调用进程环境也应带密钥，得 %v", claude.env)
	}

	codex, ok := headlessToolArgsKeyed("codex", wire.ToolProfileLead, "/run/x/m.sock", "/usr/bin/kite-daemon", "hl_call1", key, nil)
	if !ok {
		t.Fatal("codex 应能注入")
	}
	joined := strings.Join(codex.args, "\x00")
	if strings.Contains(joined, key) {
		t.Fatalf("密钥不得进 codex 的 argv：%v", codex.args)
	}
	if !strings.Contains(joined, "mcp_servers."+mcpServerName+".env_vars=['"+mcpSessionKeyEnv+"']") {
		t.Fatalf("codex 应按名继承密钥变量：%v", codex.args)
	}
	if len(codex.env) != 1 || codex.env[0] != mcpSessionKeyEnv+"="+key {
		t.Fatalf("codex 进程环境应带密钥，得 %v", codex.env)
	}

	// 不带密钥的旧调用面保持原样（无 env 条目）。
	plain, ok := headlessToolArgs("codex", wire.ToolProfileLead, "/run/x/m.sock", "/usr/bin/kite-daemon", "hl_call1", nil)
	if !ok || len(plain.env) != 0 || strings.Contains(strings.Join(plain.args, "\x00"), "env_vars") {
		t.Fatalf("无密钥时不应出现 env_vars / env：%+v", plain)
	}
}
