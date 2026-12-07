package relay

import (
	"context"
	"testing"
	"time"

	"github.com/lumenlanai/kite/wire"
)

func newACPSessionForTurn(t *testing.T) (*App, Session) {
	t.Helper()
	const (
		machine = "m-acp-turn"
		owner   = "owner-acp-turn"
		sid     = "s_44444444-4444-4444-8444-444444444444"
	)
	a := newTestApp()
	a.authn.Issue(machine, MachineScope{})
	a.authn.BindOwner(machine, owner)
	a.registry.Connect(machine, "host", "~/work", []AgentInfo{{Name: "deepseek", Installed: true, State: AgentIdle, RunIDEcho: true}}, MachineScope{})
	a.registry.SetDaemonVersion(machine, startRunIDEchoDaemon, "")
	if _, _, err := a.sessions.prepareSession(wire.SessionStart{RequestedSessionID: sid, MachineID: machine, Agent: "deepseek", Transport: wire.SessionTransportACP, StartedBy: "u"}, !a.agentEchoesRunID(machine, "deepseek")); err != nil {
		t.Fatal(err)
	}
	if err := a.sessions.Start(wire.SessionStarted{SessionID: sid, MachineID: machine, Agent: "deepseek", Vendor: "deepseek-harness", Transport: wire.SessionTransportACP}); err != nil {
		t.Fatal(err)
	}
	sess, ok := a.sessions.Get(sid)
	if !ok {
		t.Fatal("会话没建起来")
	}
	return a, sess
}

func sendDaemonTurnDone(t *testing.T, a *App, sess Session, generation, delivery string) {
	t.Helper()
	frame := mustFrame(t, wire.TypeTurnDone, wire.TurnDone{SessionID: sess.ID, RunID: sess.RunID, Generation: generation, Code: "completed"})
	if err := a.applyReliableTurnDone(context.Background(), TerminalInboxEvent{MachineID: sess.MachineID, DeliveryID: delivery, SessionID: sess.ID, Type: wire.TypeTurnDone, Frame: frame, ReceivedAt: time.Now()}); err != nil {
		t.Fatalf("turn.done 未被接受：%v", err)
	}
}

// ACP 的 daemon 自签代际可以关掉 relay 账上正在跑的同一轮。
func TestACPTurnDoneAcceptsDaemonGeneration(t *testing.T) {
	a, sess := newACPSessionForTurn(t)
	boundary, started := a.prepareTurnStarted(sess.ID)
	if !started {
		t.Fatal("应能开始一轮")
	}
	daemonGen, err := wire.DaemonGeneration(sess.ID, 7)
	if err != nil {
		t.Fatal(err)
	}
	sendDaemonTurnDone(t, a, sess, daemonGen, "dl-acp-d7")

	got, _ := a.sessions.Get(sess.ID)
	if got.DaemonTurnSeq != 7 {
		t.Fatalf("水位应前进到 7，得 %d", got.DaemonTurnSeq)
	}
	if got.Phase != wire.PhaseReady {
		t.Fatalf("这一轮应已收束（ready），得 %q", got.Phase)
	}
	if got.PhaseGeneration != "" && got.PhaseGeneration != boundary.Generation {
		t.Fatalf("阶段代号口径不对：%q（relay 签发 %q）", got.PhaseGeneration, boundary.Generation)
	}
	if a.sessions.HasUnconsumedTurnGeneration(sess.ID, boundary.Generation) {
		t.Fatalf("relay 本轮代号应已被消费（%s）", boundary.Generation)
	}
}

// 必须有的反例：旧的 daemon 代号（序号不前进）不得关掉新一轮。
func TestACPOldDaemonGenerationCannotCloseNewTurn(t *testing.T) {
	a, sess := newACPSessionForTurn(t)
	if _, started := a.prepareTurnStarted(sess.ID); !started {
		t.Fatal("第一轮应能开始")
	}
	first, _ := wire.DaemonGeneration(sess.ID, 7)
	sendDaemonTurnDone(t, a, sess, first, "dl-acp-first")
	countAfterFirst := len(mustEvents(t, a, sess))

	if _, started := a.prepareTurnStarted(sess.ID); !started {
		t.Fatal("第二轮应能开始")
	}
	old, _ := wire.DaemonGeneration(sess.ID, 5)
	sendDaemonTurnDone(t, a, sess, old, "dl-acp-old")

	got, _ := a.sessions.Get(sess.ID)
	if got.Phase != wire.PhaseTurnRunning {
		t.Fatalf("旧代际不得关掉新一轮：phase 应仍为 turn_running，得 %q", got.Phase)
	}
	if got.DaemonTurnSeq != 7 {
		t.Fatalf("水位不得回退：应仍为 7，得 %d", got.DaemonTurnSeq)
	}
	if n := len(mustEvents(t, a, sess)); n != countAfterFirst {
		t.Fatalf("旧代际不得产生新事件：前 %d 条，现 %d 条", countAfterFirst, n)
	}

	// 同一轮里更新的代号仍然可以关。
	next, _ := wire.DaemonGeneration(sess.ID, 8)
	sendDaemonTurnDone(t, a, sess, next, "dl-acp-next")
	if got, _ := a.sessions.Get(sess.ID); got.Phase != wire.PhaseReady {
		t.Fatalf("前进的 daemon 代号应能收轮，得 %q", got.Phase)
	}
}

func mustEvents(t *testing.T, a *App, sess Session) []AgentEvent {
	t.Helper()
	events, err := a.agentEvents.ListAgentEvents(context.Background(), "owner-acp-turn", 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	out := make([]AgentEvent, 0, len(events))
	for _, ev := range events {
		if ev.SessionID == sess.ID {
			out = append(out, ev)
		}
	}
	return out
}
