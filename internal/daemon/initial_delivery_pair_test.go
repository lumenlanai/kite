package daemon

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/internal/convproj"
	"github.com/lumenlanai/kite/wire"
)

// 超长的主持交接说明没法随启动参数送入，由云端随后按送达发来：对话里只有一条，并记为已送达。
func TestLongHandoffOpeningPairsWithItsDelivery(t *testing.T) {
	home, workspace := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "fixture") // CI 上没有登录态，未登录会在起进程前被拒
	t.Setenv("KITE_DAEMON_CONF_FILE", filepath.Join(t.TempDir(), "daemon.env"))
	bin := filepath.Join(home, "claude")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\necho '2.1.330 (Claude Code)'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	oldSession, oldWait := newTermSession, deliverPairTimeout
	deliverPairTimeout = 1500 * time.Millisecond // 生产 15 秒；只为跑得快
	t.Cleanup(func() { newTermSession, deliverPairTimeout = oldSession, oldWait })
	brief := "【云鸢 · 主持交接】你现在是任务的主持。\n\n" + strings.Repeat("- 「示例任务：整理演示清单并补上说明文字」· 示例成员 · 已结束\n", 250) + "接下来：先核对各对话的状态。"
	be := &slowInputClaude{exited: make(chan struct{}), reading: true}
	var ps *ptySession
	var argv []string
	newTermSession = func(p *ProcSupervisor, id string, tty ttySpec, _ string, args []string, dir string, _ []string, _, _ uint16) (termSession, error) {
		argv, ps = args, newPTYSession(p, id, tty, dir, be, 100, 30)
		be.ps = ps
		// 真实记录里长粘贴外面有一层包装标签。
		be.onSubmit = func(string) {
			line := nativeRecord(t, map[string]any{"type": "user", "uuid": "opening", "isSidechain": false, "userType": "external", "origin": map[string]any{"kind": "human"},
				"message": map[string]any{"role": "user", "content": "<pasted_content id=\"73ca\">\n" + brief + "\n</pasted_content id=\"73ca\">\n"}})
			ps.queueConvLine(nativeLine{Data: line, End: int64(len(line)) + 1})
			ps.flushConvLines(true)
		}
		be.state.Lock()
		be.renderLocked()
		be.state.Unlock()
		return ps, nil
	}
	link := &RelayLink{ctx: t.Context(), log: zap.NewNop(), send: make(chan linkItem, 1024)}
	sup := NewProcSupervisor(t.Context(), &Config{ClaudeBin: bin, MachineID: "m1"}, func(f wire.Frame) {
		if f.Type == wire.TypeTermDelivered {
			link.send <- linkItem{Frame: f}
		}
	}, nil, zap.NewNop())
	link.sup = sup
	link.wireSessionSettled()
	t.Cleanup(func() { releaseAndWaitTestSessions(t, sup, sup.CloseAll) })
	sid, err := sup.StartAgent(wire.SessionStart{Agent: "claude", Workspace: workspace, RequestedSessionID: "s_00000000-0000-4000-8000-000000000001", StartedBy: "owner",
		InitialPrompt: brief, InitialPromptClass: wire.ConvClassHandoff, InitialDeliveryID: "initial:s_00000000-0000-4000-8000-000000000001"})
	if err != nil || ps == nil || slices.Contains(argv, brief) {
		t.Fatalf("超长首条应在起进程之后送达：err=%v argv=%d 项", err, len(argv))
	}
	id := "delivery:" + deliveryDigest("owner\x00"+sid+"\x00initial:"+sid)
	f, err := wire.NewFrame(wire.TypeTermDeliver, wire.TermDeliver{SessionID: sid, DeliveryID: id, Text: brief, Generation: "g1", Source: "session_mcp", Initial: true})
	if err != nil {
		t.Fatal(err)
	}
	link.dispatch(f)
	var got wire.TermDelivered
	for deadline := time.After(20 * time.Second); got.Outcome != wire.DeliverDelivered && got.Outcome != wire.DeliverNotConfirmed && got.Outcome != wire.DeliverFailed; {
		select {
		case item := <-link.send:
			if err := item.Frame.Decode(&got); err != nil {
				t.Fatal(err)
			}
		case <-deadline:
			t.Fatalf("没等到送达结果：%+v", got)
		}
	}
	var users []wire.ConvItem
	for _, it := range ps.convProj.Snapshot(wire.ConvSnapshotRequest{Limit: convproj.MaxSnapshotItems}).Items {
		if it.Kind == wire.ConvKindUser {
			users = append(users, it)
		}
	}
	_, sent := be.screen()
	if got.DeliveryID != id || got.Outcome != wire.DeliverDelivered || len(sent) != 1 || len(users) != 1 || users[0].DeliveryID != id || users[0].Sender == nil || users[0].Sender.Class != wire.ConvClassHandoff {
		t.Fatalf("开场应只有一条且已送达：回报 %+v，发出 %d 次，对话里 %+v", got, len(sent), users)
	}
}
