//go:build !windows

package daemon

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/lumenlanai/kite/wire"
)

// 🔴 真机门：首句以 `-` 开头（用户粘贴的 markdown 列表）随 argv 启动后，真 CLI 必须
// 进入交互、把这一句当首条消息答完，并且**还活着**。2026-10-05 生产上 claude 陪同行动启动 1.4s 即
// session.done，根因就是这一句被当成了命令行选项。只有真 CLI 能证明 `--` 在这一版里仍是「选项
// 结束」——参数解析是厂商说了算。每家花一次极小的模型调用。
func TestRealCLILeadingDashInitialPromptKeepsSession(t *testing.T) {
	requireRealCLI(t)
	ws, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ vendor, bin, perm string }{
		{"claude-code", "claude", "bypassPermissions"},
		{"codex", "codex", "auto"},
	} {
		t.Run(tc.vendor, func(t *testing.T) {
			bin, ok := resolveAgentBin(tc.bin)
			if !ok {
				t.Skipf("本机没装 %s", tc.bin)
			}
			sup, sink := hardeningSup(t)
			defer sup.CloseAll()
			sid := "dash-" + tc.bin
			const prompt = "- 这是一次启动验证：只回复 DASH_OK 这几个字母，不要调用任何工具。"
			if err := sup.spawnPTYSession(sid, AgentSpec{Bin: bin}, sessionMeta{
				vendor: tc.vendor, agent: tc.vendor, kind: wire.SessionKindAgent, workspace: ws,
				permissionMode: wire.PermissionMode(tc.perm), initialPrompt: prompt,
			}, true, "", 160, 42); err != nil {
				t.Fatal(err)
			}
			sup.mu.Lock()
			ps := sup.sessions[sid].(*ptySession)
			sup.mu.Unlock()

			ended := func() bool {
				sink.mu.Lock()
				defer sink.mu.Unlock()
				for _, f := range sink.frames {
					if f.Type == wire.TypeSessionDone {
						return true
					}
				}
				return false
			}
			deadline := time.Now().Add(120 * time.Second)
			for time.Now().Before(deadline) {
				if ended() {
					b, _, _, _ := ps.Snapshot()
					t.Fatalf("🔴 首句以 - 开头时会话直接结束了：%s", stripCSIAndCR(b))
				}
				b, _, _, _ := ps.Snapshot()
				// 回显里有 DASH_OK（首句本身），答复里再出现一次才算答完。
				if strings.Count(string(stripCSIAndCR(b)), "DASH_OK") >= 2 {
					time.Sleep(3 * time.Second)
					if ended() {
						t.Fatal("🔴 答完之后会话退出了，陪同主对话需要留在交互里")
					}
					return
				}
				time.Sleep(500 * time.Millisecond)
			}
			b, _, _, _ := ps.Snapshot()
			t.Fatalf("真 %s 没答出首句：%s", tc.bin, stripCSIAndCR(b))
		})
	}
}
