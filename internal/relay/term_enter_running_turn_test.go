package relay

import (
	"testing"

	"github.com/lumenlanai/kite/wire"
)

// 用户 2026-11-04 拍板：终端会话这一轮还在跑时，终端里亲手敲的回车直接送进原生 TUI，由智能体自己排队，
// 不再被 relay 拒掉（曾提示「暂时无法安全提交本轮」）。账本不为它另开一轮。
func TestTermEnterJoinsRunningPTYTurn(t *testing.T) {
	a := newTestApp()
	sid := "s_00000000-0000-4000-8000-0000000000e2"
	startNonLegacySession(t, a, "m1", sid)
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
