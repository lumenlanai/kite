//go:build !windows

package daemon

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/lumenlanai/kite/wire"
)

// 真 Codex 回复第一轮后，daemon 上报临时线程生成的标题，Codex 自己的目录名保持稳定。
func TestRealCLICodexTitleIsSummarized(t *testing.T) {
	requireRealCLI(t)
	bin, ok := resolveAgentBin("codex")
	if !ok {
		t.Fatal("本机没装 codex")
	}
	ws, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	sup, sink := hardeningSup(t)
	defer sup.CloseAll()
	const sid = "codex-title"
	if err := sup.spawnPTYSession(sid, AgentSpec{Bin: bin}, sessionMeta{vendor: "codex", agent: "codex", workspace: ws, permissionMode: "auto"}, false, "", 160, 42); err != nil {
		t.Fatal(err)
	}
	sup.mu.Lock()
	ps := sup.sessions[sid].(*ptySession)
	sup.mu.Unlock()
	end := time.Now().Add(50 * time.Second)
	ready := false
	for time.Now().Before(end) && !ready {
		b, _, _, _ := ps.Snapshot()
		ready = strings.Contains(string(stripCSIAndCR(b)), "GPT-")
		if !ready {
			time.Sleep(200 * time.Millisecond)
		}
	}
	if !ready {
		b, _, _, _ := ps.Snapshot()
		t.Fatalf("真 Codex TUI 没起来：%s", stripCSIAndCR(b))
	}
	time.Sleep(2 * time.Second)
	const prompt = "给短视频栏目《厨房有道》第五期起一个标题。只回一行标题，不要调用任何工具。"
	if err := sup.Prompt(wire.SessionPrompt{SessionID: sid, Text: prompt}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(90 * time.Second)
	for time.Now().Before(deadline) {
		sink.mu.Lock()
		for _, f := range sink.frames {
			if f.Type != wire.TypeSessionAITitle {
				continue
			}
			var ev wire.SessionAITitle
			if err := f.Decode(&ev); err != nil {
				sink.mu.Unlock()
				t.Fatal(err)
			}
			sink.mu.Unlock()
			t.Logf("上报的会话名：%q explicit=%v", ev.Title, ev.Explicit)
			if ev.SessionID != sid || ev.Explicit || ev.Title == "" || len([]rune(ev.Title)) > aiTitleMaxLen ||
				strings.HasPrefix(prompt, strings.TrimSuffix(ev.Title, "…")) {
				t.Fatalf("会话名应是总结标题：%+v", ev)
			}
			cs := ps.codexProto.Load()
			if cs == nil {
				t.Fatal("Codex app-server 会话不存在")
			}
			cs.mu.Lock()
			threadID := cs.threadID
			cs.mu.Unlock()
			index, err := os.ReadFile(codexSessionIndexPath())
			if err != nil {
				t.Fatal(err)
			}
			if name, want := codexThreadNameFromIndex(index, threadID), codexThreadName(ws); name != want {
				t.Fatalf("Codex 原生会话列表名=%q，要目录名 %q", name, want)
			}
			return
		}
		sink.mu.Unlock()
		time.Sleep(500 * time.Millisecond)
	}
	t.Fatal("🔴 等了 90 秒，daemon 没有上报 Codex 会话名")
}
