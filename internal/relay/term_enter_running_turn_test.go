package relay

import (
	"net/http"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/notify"
	"github.com/lumenlanai/kite/wire"
)

// 用户 2026-11-04 拍板：终端会话这一轮还在跑时，终端里亲手敲的回车直接送进原生 TUI，由智能体自己排队，
// 不再被 relay 拒掉（曾提示「暂时无法安全提交本轮」）。账本不为它另开一轮。
func TestTermEnterJoinsRunningPTYTurn(t *testing.T) {
	a := newTestApp()
	sid := "s_00000000-0000-4000-8000-0000000000e2"
	a.authn.Issue("m1", MachineScope{})
	a.authn.BindOwner("m1", "u")
	session := startNonLegacySession(t, a, "m1", sid)
	if a.termEnterJoinsRunningTurn(sid) {
		t.Fatal("就绪时回车照常开一轮，不该走「并入本轮」")
	}
	first, _, ok := a.prepareUserTurnStartedReason(sid)
	if !ok {
		t.Fatal("就绪时用户回车应能开始一轮")
	}
	if !a.termEnterJoinsRunningTurn(sid) {
		t.Fatal("一轮在跑时，终端回车应直接交给智能体，而不是被拒")
	}
	// 并入本轮不改账本：仍是原来那一轮。
	got, _ := a.sessions.Get(sid)
	if got.Phase != wire.PhaseTurnRunning || got.PhaseGeneration != first.Generation {
		t.Fatalf("账本不该被终端回车改动：%+v", got)
	}
	// 程序化入口（队列投递、提醒）仍排在本轮之后，不受影响。
	if _, ok := a.prepareTurnStartedWithSource(sid, false); ok {
		t.Fatal("程序化入口不该在本轮进行中另开一轮")
	}

	if _, _, err := a.sessions.AppendDurable(sid, mustFrame(t, wire.TypeTurnDone, wire.TurnDone{SessionID: sid, Code: "success", Usage: &wire.Usage{InputTokens: 3}}), "previous-turn"); err != nil {
		t.Fatal(err)
	}
	before, _, _ := a.buildHistoryWindow(wire.SessionHistoryWindowRequest{SessionID: sid})
	// 带一句摘要：撤掉提前返回时，站内通知与派出方事件都会各多一条。
	done := wire.TurnDone{SessionID: sid, RunID: session.RunID, Generation: first.Generation, Code: wire.TurnDoneCodeNoAgentTurn, Message: "MCP 已重连"}
	inbox := TerminalInboxEvent{MachineID: "m1", SessionID: sid, DeliveryID: "enter-local", Frame: mustFrame(t, wire.TypeTurnDone, done)}
	counts := func() (notices, events int) {
		list, err := a.notify.Store().(notify.LocalCenterStore).List(t.Context(), "u", notify.CategorySession, "", 100)
		agentEvents, eventsErr := a.agentEvents.ListAgentEvents(t.Context(), "u", 0, 100)
		if err != nil || eventsErr != nil {
			t.Fatal(err, eventsErr)
		}
		return len(list), len(agentEvents)
	}
	noticesBefore, eventsBefore := counts()
	if err := a.applyReliableTurnDone(t.Context(), inbox); err != nil {
		t.Fatal(err)
	}
	if notices, events := counts(); notices != noticesBefore || events != eventsBefore {
		t.Fatalf("本地命令结束不该通知或记智能体轮次：通知 %d→%d，事件 %d→%d", noticesBefore, notices, eventsBefore, events)
	}
	got, _ = a.sessions.Get(sid)
	if got.Phase != wire.PhaseReady || got.Code != "" || got.PhaseFailure != nil {
		t.Fatalf("本地命令结束后应回到 Ready：%+v", got)
	}
	after, _, _ := a.buildHistoryWindow(wire.SessionHistoryWindowRequest{SessionID: sid})
	if before.State == nil || before.State.Usage == nil || after.State == nil || after.State.Usage == nil ||
		*before.State.Usage != *after.State.Usage {
		t.Fatalf("本地命令改变了历史用量：%+v → %+v", before.State, after.State)
	}
	if _, found, err := a.sessions.TurnDoneByGeneration(sid, first.Generation); err != nil || !found {
		t.Fatalf("可靠事件未落盘：found=%v err=%v", found, err)
	}
	next, _, ok := a.prepareUserTurnStartedReason(sid)
	if !ok {
		t.Fatal("本地命令后的下一次回车无法开轮")
	}
	for _, id := range []string{"enter-local", "enter-local-other-delivery"} {
		inbox.DeliveryID = id
		if err := a.applyReliableTurnDone(t.Context(), inbox); err != nil {
			t.Fatalf("重投 %s 应幂等返回：%v", id, err)
		}
	}
	for _, generation := range []string{"", "not-current", wire.DaemonGenerationPrefix + sid + ":1"} {
		done.Generation = generation
		inbox.DeliveryID, inbox.Frame = "invalid-"+generation, mustFrame(t, wire.TypeTurnDone, done)
		if err := a.applyReliableTurnDone(t.Context(), inbox); !isPermanentTerminalInboxError(err) {
			t.Fatalf("无效代次 %q 的拒绝结果：%v", generation, err)
		}
	}
	got, _ = a.sessions.Get(sid)
	if got.Phase != wire.PhaseTurnRunning || got.PhaseGeneration != next.Generation {
		t.Fatalf("重放或拒绝的事件结束了新一轮：%+v", got)
	}

	e := newStagedCoreEnv(t)
	for _, id := range []string{"head", "tail"} {
		if status, _ := e.call(http.MethodPost, "", map[string]any{"id": id, "text": id}); status != http.StatusAccepted {
			t.Fatalf("暂存 %s：HTTP %d", id, status)
		}
		e.noDelivery(id)
	}
	stagedDone := TerminalInboxEvent{MachineID: "M1", SessionID: e.sid, DeliveryID: "close-staged-enter",
		Frame: mustFrame(t, wire.TypeTurnDone, wire.TurnDone{SessionID: e.sid, Generation: e.gen, Code: wire.TurnDoneCodeNoAgentTurn})}
	for range 2 {
		if err := e.app.applyReliableTurnDone(t.Context(), stagedDone); err != nil {
			t.Fatalf("可靠本地命令结束：%v", err)
		}
	}
	if _, ok := e.delivery("head"); !ok {
		t.Fatal("本地命令结束后未唤醒队首")
	}
	e.noDelivery("tail")

	wsApp := NewAppWithDeps(&Config{}, zap.NewNop(), AppDeps{TerminalInbox: newDurableMemTerminalInbox()})
	wsApp.terminalInboxReady = true
	for _, reliable := range []bool{false, true} {
		const machine = "m-enter-turn-cap"
		conn := openDaemonWS(t, wsApp, machine)
		hello := wire.Hello{MachineID: machine}
		if reliable {
			hello.Caps = []string{wire.CapDaemonEventAck}
		}
		writeDaemonFrame(t, conn, mustFrame(t, wire.TypeHello, hello))
		frames := startDaemonFrameLog(conn)
		var ack wire.HelloAck
		if err := frames.wait(t, func(f wire.Frame) bool { return f.Type == wire.TypeHelloAck }, 3*time.Second).Decode(&ack); err != nil {
			t.Fatal(err)
		}
		if !ack.OK || wire.HasCap(ack.Caps, wire.CapTurnNoAgentV1) != reliable {
			t.Fatalf("可靠通道 %v 的 hello.ack 能力：%v", reliable, ack.Caps)
		}
		_ = conn.Close()
	}

}

// DSH 走 ACP、没有终端；它的轮次由协议明确给出，账本照旧把关。
func TestTermEnterDoesNotBypassACPTurn(t *testing.T) {
	a := newTestApp()
	sid := "s_00000000-0000-4000-8000-0000000000e3"
	a.registry.Connect("m2", "host-m2", "~/work", []AgentInfo{{Name: "deepseek", Installed: true, State: AgentIdle, RunIDEcho: true}}, MachineScope{})
	a.registry.SetDaemonVersion("m2", startRunIDEchoDaemon, "")
	start := wire.SessionStart{RequestedSessionID: sid, MachineID: "m2", Agent: "deepseek", StartedBy: "u", Transport: wire.SessionTransportACP}
	if _, _, err := a.sessions.prepareSession(start, false); err != nil {
		t.Fatal(err)
	}
	if err := a.sessions.Start(wire.SessionStarted{SessionID: sid, MachineID: "m2", Agent: "deepseek", Transport: wire.SessionTransportACP}); err != nil { // 承载由 daemon 在 session.started 里报
		t.Fatal(err)
	}
	if s, _ := a.sessions.Get(sid); s.Transport != wire.SessionTransportACP {
		t.Fatalf("前置：会话应是 ACP 承载，实际 %q", s.Transport)
	}
	if _, _, ok := a.prepareUserTurnStartedReason(sid); !ok {
		t.Fatal("前置：就绪时应能开始一轮")
	}
	if a.termEnterJoinsRunningTurn(sid) {
		t.Fatal("ACP 会话的轮次由协议把关，不走「并入本轮」")
	}
}
