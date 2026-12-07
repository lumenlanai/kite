package daemon

import (
	"os"
	"path/filepath"
	"strings"
)

// 各家 CLI 的配置目录只在这里决定。claude 认 `CLAUDE_CONFIG_DIR`，codex 认 `CODEX_HOME`，
// 未设时回落 `<home>/.claude` / `<home>/.codex`。登录探测、默认模型读取、会话落盘定位、
// 会话名旁路等凡是要进这两个目录的地方都从这里取，不各自拼 `~/.xxx`。

// claudeConfigDirOverride 返回 `CLAUDE_CONFIG_DIR`（去首尾空白），未设返回空。
func claudeConfigDirOverride() string {
	return strings.TrimSpace(os.Getenv("CLAUDE_CONFIG_DIR"))
}

// codexHomeOverride 返回 `CODEX_HOME`（去首尾空白），未设返回空。
func codexHomeOverride() string {
	return strings.TrimSpace(os.Getenv("CODEX_HOME"))
}

// claudeConfigDir 返回 claude 的配置目录：设了 `CLAUDE_CONFIG_DIR` 用它，否则 `<home>/.claude`。
// home 为空且未设环境变量 → 返回空（调用侧按「探不到」处理）。
func claudeConfigDir(home string) string {
	if d := claudeConfigDirOverride(); d != "" {
		return d
	}
	if home == "" {
		return ""
	}
	return filepath.Join(home, ".claude")
}

// codexHomeDir 返回 codex 的配置目录：设了 `CODEX_HOME` 用它，否则 `<home>/.codex`。
// home 为空且未设环境变量 → 返回空。
func codexHomeDir(home string) string {
	if d := codexHomeOverride(); d != "" {
		return d
	}
	if home == "" {
		return ""
	}
	return filepath.Join(home, ".codex")
}
