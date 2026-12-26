package daemon

import (
	"fmt"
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

// 开场没随启动参数送入（超长、带暂存附件），由云端随后按送达发来：对话里只有一条并记为已送达；
// 交接开场记成交接说明，普通新建对话的首条仍是用户自己的话。
func TestLongHandoffOpeningPairsWithItsDelivery(t *testing.T) {
	for _, tc := range []struct {
		name, class, source string
		staged              bool // 带暂存附件：启动帧里没有正文和首条编号，附件路径行随送达正文来
	}{
		{"超长交接", wire.ConvClassHandoff, "session_mcp", false},
		{"带暂存附件的交接", wire.ConvClassHandoff, "session_mcp", true},
		{"带暂存附件的普通新建", "", "web", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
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
			text, prompt, initialID := brief, brief, "initial:s_00000000-0000-4000-8000-000000000001"
			if tc.staged {
				text, prompt, initialID = brief+"\n@"+filepath.Join(workspace, "notes.txt"), "", ""
			}
			be := &slowInputClaude{exited: make(chan struct{}), reading: true}
			var ps *ptySession
			var argv []string
			newTermSession = func(p *ProcSupervisor, id string, tty ttySpec, _ string, args []string, dir string, _ []string, _, _ uint16) (termSession, error) {
				argv, ps = args, newPTYSession(p, id, tty, dir, be, 100, 30)
				be.ps = ps
				// 真实记录里长粘贴外面有一层包装标签。
				be.onSubmit = func(string) {
					line := nativeRecord(t, map[string]any{"type": "user", "uuid": "opening", "isSidechain": false, "userType": "external", "origin": map[string]any{"kind": "human"},
						"message": map[string]any{"role": "user", "content": "<pasted_content id=\"73ca\">\n" + text + "\n</pasted_content id=\"73ca\">\n"}})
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
				InitialPrompt: prompt, InitialPromptClass: tc.class, InitialDeliveryID: initialID})
			if err != nil || ps == nil || slices.Contains(argv, brief) {
				t.Fatalf("超长首条应在起进程之后送达：err=%v argv=%d 项", err, len(argv))
			}
			id := "delivery:" + deliveryDigest("owner\x00"+sid+"\x00initial:"+sid)
			f, err := wire.NewFrame(wire.TypeTermDeliver, wire.TermDeliver{SessionID: sid, DeliveryID: id, Text: text, Generation: "g1", Source: tc.source, Initial: true})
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
			if got.DeliveryID != id || got.Outcome != wire.DeliverDelivered || len(sent) != 1 || len(users) != 1 || users[0].DeliveryID != id || !openingSentBy(users[0].Sender, tc.class) {
				t.Fatalf("开场应只有一条、已送达且发送者正确：回报 %+v，发出 %d 次，对话里 %+v", got, len(sent), users)
			}
		})
	}
}

// openingSentBy：有类别的开场记成云鸢送的那一类；没有类别的是用户自己的话。
func openingSentBy(sender *wire.ConvSender, class string) bool {
	if class == "" {
		return sender == nil || sender.Kind == wire.ConvSenderUser
	}
	return sender != nil && sender.Kind == wire.ConvSenderSystem && sender.Class == class
}

// ACP 对话（DeepSeek 等）的开场走送达时，与终端类对话同一口径。
func TestACPOpeningDeliveryShowsItsClass(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		class   string
		restart bool // 开场还没送到电脑端就重启，接回后才送达
	}{{wire.ConvClassHandoff, false}, {wire.ConvClassDispatch, false}, {"", false}, {wire.ConvClassHandoff, true}} {
		class := tc.class
		t.Run(fmt.Sprintf("class=%s restart=%t", class, tc.restart), func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("KITE_DAEMON_CONF_FILE", filepath.Join(dir, "daemon.env"))
			t.Setenv("KITE_ACP_FAKE_ENTRY", "main")
			t.Setenv("KITE_ACP_FAKE_MODE", "conv_ingest")
			t.Setenv("KITE_ACP_FAKE_TRACE", filepath.Join(dir, "trace.jsonl"))
			start := func() *ProcSupervisor {
				return NewProcSupervisor(t.Context(), &Config{Workspace: dir, AgentBins: map[string]AgentSpec{"antigravity": {Bin: self}}}, func(wire.Frame) {}, nil, zap.NewNop())
			}
			p := start()
			t.Cleanup(func() { releaseAndWaitTestSessions(t, p, p.CloseAll) })
			sid, err := p.StartAgent(wire.SessionStart{Agent: "agy", Workspace: dir, Transport: wire.SessionTransportACP, RunID: "opening",
				InitialPromptClass: class, InitialDeliveryID: "initial:opening"})
			if err != nil {
				t.Fatal(err)
			}
			if tc.restart {
				releaseAndWaitTestSessions(t, p, p.CloseAll)
				p = start()
				if err := p.ResumeSession(wire.SessionResume{SessionID: sid, RunID: "resumed"}); err != nil {
					t.Fatal(err)
				}
			}
			s := p.acpSessionFor(sid)
			if s == nil {
				t.Fatal("ACP 对话没有登记")
			}
			source := "web"
			if class != "" {
				source = "session_mcp"
			}
			cmd := wire.TermDeliver{SessionID: sid, DeliveryID: "delivery:opening", Text: "接下来核对清单。", Source: source, Generation: "g1", Initial: true}
			if got := s.Deliver(cmd); got.Outcome == wire.DeliverFailed || got.Outcome == wire.DeliverReady {
				t.Fatalf("开场没有被受理：%+v", got)
			}
			var users []wire.ConvItem
			for deadline := time.Now().Add(10 * time.Second); len(users) == 0 && time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
				snapshot, _ := p.ConversationSnapshot(sid)
				for _, it := range snapshot.Items {
					if it.Kind == wire.ConvKindUser {
						users = append(users, it)
					}
				}
			}
			if len(users) != 1 || users[0].DeliveryID != cmd.DeliveryID || !openingSentBy(users[0].Sender, class) {
				t.Fatalf("对话里的开场：%+v", users)
			}
		})
	}
}
