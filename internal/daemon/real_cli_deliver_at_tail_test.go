//go:build !windows

package daemon

import (
	"bufio"
	"bytes"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lumenlanai/kite/wire"
)

func TestRealCLIDeliverAtTailCodex(t *testing.T) {
	requireRealCLI(t)
	runRealCLIDeliverAtTail(t, "codex")
}

func runRealCLIDeliverAtTail(t *testing.T, vendor string) {
	if os.Getenv("KITE_REAL_CLI_TEST") == "" {
		t.Skip("真机门：设 KITE_REAL_CLI_TEST=1 才跑（起真 PTY，会少量消耗额度）")
	}
	cfgDir := isolateAgentHome(t, vendor)
	r := startRealDeliveryRig(t, vendor)
	ev := &realEvidence{}
	defer ev.flush(t, "deliver-at-tail-"+vendor)
	ev.put("configDir", cfgDir)

	res := r.deliver("tail-1", atTailBody, 90*time.Second)
	ev.put("deliver", res)
	if res.Outcome != wire.DeliverWritten {
		t.Fatalf("结尾带 @ 词的消息应一次提交出去：%+v\n%s", res, r.screen())
	}
	if _, ok := r.waitResult("tail-1", wire.DeliverDelivered, 120*time.Second); !ok {
		t.Fatalf("记录里没有配对到这一条：%+v\n%s", r.results("tail-1"), r.screen())
	}
	waitRealIdle(t, r, 180*time.Second)

	// 一、记录里的用户正文逐字节等于原文。
	path, _ := r.ps.convSrcPath.Load().(string)
	if path == "" {
		t.Fatal("没有绑定原生记录文件")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var found string
	for _, s := range nativeUserTexts(vendor, raw) {
		if strings.Contains(s, "只回复 OK") {
			found = s
			break
		}
	}
	ev.put("transcript.userHex", hex.EncodeToString([]byte(found)))
	ev.put("expected.hex", hex.EncodeToString([]byte(atTailBody)))
	if found == "" {
		t.Fatalf("原生记录里没有找到这条用户消息：\n%s", r.transcriptTail(3000))
	}
	if hex.EncodeToString([]byte(found)) != hex.EncodeToString([]byte(atTailBody)) {
		t.Fatalf("记录里的用户正文与原文不同：\n记录 %q\n原文 %q", found, atTailBody)
	}

	// 二、收到回复：这条用户消息之后，记录里有智能体的回答且含 OK。
	idx := bytes.Index(raw, []byte("只回复 OK"))
	if idx < 0 {
		idx = 0
	}
	tail := string(raw[idx:])
	if !strings.Contains(tail, "OK") || !(strings.Contains(tail, `"assistant"`) || strings.Contains(tail, "agent_message")) {
		t.Fatalf("没有看到智能体的回复：\n%s", r.transcriptTail(3000))
	}
}

// isolateAgentHome 建一个临时配置目录并让随后起的 CLI 用它；返回目录。没有可复制的凭据就跳过。
func isolateAgentHome(t *testing.T, vendor string) string {
	t.Helper()
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("没有 HOME，无法复制凭据")
	}
	dir := t.TempDir()
	copyFile := func(src, dst string) bool {
		raw, err := os.ReadFile(src)
		if err != nil {
			return false
		}
		return os.WriteFile(dst, raw, 0o600) == nil
	}
	if vendor == "codex" {
		if !copyFile(filepath.Join(home, ".codex", "auth.json"), filepath.Join(dir, "auth.json")) {
			t.Skip("没有 ~/.codex/auth.json，跳过 Codex 真机门")
		}
		cfg, _ := os.ReadFile(filepath.Join(home, ".codex", "config.toml"))
		// 这个工作树 在隔离配置里是全新的：把它与工作目录标成已信任，不让它弹信任确认。
		wd, _ := os.Getwd()
		var extra strings.Builder
		for _, p := range []string{wd, filepath.Dir(filepath.Dir(wd))} {
			extra.WriteString("\n[projects.\"" + p + "\"]\ntrust_level = \"trusted\"\n")
		}
		if err := os.WriteFile(filepath.Join(dir, "config.toml"), append(cfg, extra.String()...), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("CODEX_HOME", dir)
		if os.Getenv("KITE_REAL_CODEX_MODEL") == "" {
			t.Setenv("KITE_REAL_CODEX_MODEL", "gpt-6-luna")
		}
		return dir
	}
	if !copyFile(filepath.Join(home, ".claude", ".credentials.json"), filepath.Join(dir, ".credentials.json")) {
		t.Skip("没有 ~/.claude/.credentials.json，跳过 Claude 真机门")
	}
	copyFile(filepath.Join(home, ".claude.json"), filepath.Join(dir, ".claude.json"))
	copyFile(filepath.Join(home, ".claude", "settings.json"), filepath.Join(dir, "settings.json"))
	scrubParentClaudeEnv(t)
	t.Setenv("CLAUDE_CONFIG_DIR", dir)
	return dir
}

// nativeUserTexts 取原生记录里每条用户消息的正文原文（按出现顺序）。
func nativeUserTexts(vendor string, raw []byte) []string {
	var out []string
	rd := bufio.NewReaderSize(bytes.NewReader(raw), 1<<20)
	for {
		line, err := rd.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			var rec map[string]any
			if json.Unmarshal(line, &rec) == nil {
				out = append(out, userTextsOfRecord(vendor, rec)...)
			}
		}
		if err == io.EOF || err != nil {
			return out
		}
	}
}

func userTextsOfRecord(vendor string, rec map[string]any) []string {
	var parts []any
	switch vendor {
	case "codex":
		pl, _ := rec["payload"].(map[string]any)
		if rec["type"] != "response_item" || pl["type"] != "message" || pl["role"] != "user" {
			return nil
		}
		parts, _ = pl["content"].([]any)
		var texts []string
		for _, p := range parts {
			if m, ok := p.(map[string]any); ok && m["type"] == "input_text" {
				if s, ok := m["text"].(string); ok {
					texts = append(texts, s)
				}
			}
		}
		return texts
	default:
		msg, _ := rec["message"].(map[string]any)
		if rec["type"] != "user" || msg["role"] != "user" {
			return nil
		}
		if s, ok := msg["content"].(string); ok {
			return []string{s}
		}
		parts, _ = msg["content"].([]any)
		var texts []string
		for _, p := range parts {
			if m, ok := p.(map[string]any); ok && m["type"] == "text" {
				if s, ok := m["text"].(string); ok {
					texts = append(texts, s)
				}
			}
		}
		return texts
	}
}

const atTailBody = "只回复 OK，不要做别的 @PC-A"

// 🔴 真机门（D-INPUT · C32 · 「结尾 @ 送达」）：正文以半角 @ 词结尾的消息，走送达事务，原样进智能体自己的输入。
//
// Codex 在粘贴以 @ 词结尾的正文后会打开提及菜单，菜单会吃掉回车；送达事务看见菜单只按一次 Esc 收起，再提交。
// Claude Code 没有这一步（它只有文件建议，不拦回车）。两家各发一条 `只回复 OK，不要做别的 @PC-A`，断言：
//
//	· 记录里的用户正文逐字节等于原文（claude 看 user content，codex 看 response_item 的 input_text）；
//	· 收到回复；
//	· codex 走官方接口，正文不经输入框；claude 照旧敲进终端。
//
// 配置目录是隔离的（CLAUDE_CONFIG_DIR / CODEX_HOME 指向临时目录，只复制凭据与必要配置，0600，结束随目录删除），
// 起进程前清掉外层 Claude 会话遗留的 CLAUDE_CODE_*；用户真实的 ~/.claude、~/.codex 全程不读写配置之外的东西。
// 会真调模型（只回复两个字母，消耗很小）。运行：
//
//	KITE_REAL_CLI_TEST=1 go test ./apps/kite-daemon/ -run TestRealCLIDeliverAtTail -v
func TestRealCLIDeliverAtTailClaudeCode(t *testing.T) {
	requireRealCLI(t)
	runRealCLIDeliverAtTail(t, "claude-code")
}
