package relay

import (
	"context"
	"testing"
	"time"

	"github.com/lumenlanai/kite/wire"
)

// 「这个账号用不了这个模型」：码、模型名与原生那一行要一路带到会话阶段视图，
// 网页才能把 {model} 填进文案、把原文放进「详情」。回归验证：去掉 phaseTurnDone 里的 failure 合成 → 红。
func TestModelNotAvailableTurnDoneCarriesModelAndDetail(t *testing.T) {
	const (
		machine = "m-c1"
		owner   = "owner-c1"
		sid     = "s_33333333-3333-4333-8333-333333333333"
	)
	a := newTestApp()
	a.authn.Issue(machine, MachineScope{})
	a.authn.BindOwner(machine, owner)
	a.registry.Connect(machine, "host", "~/work", []AgentInfo{{Name: "codex", Installed: true, State: AgentIdle, RunIDEcho: true}}, MachineScope{})
	a.registry.SetDaemonVersion(machine, startRunIDEchoDaemon, "")

	if _, _, err := a.sessions.prepareSession(wire.SessionStart{RequestedSessionID: sid, MachineID: machine, Agent: "codex", StartedBy: "u"}, !a.agentEchoesRunID(machine, "codex")); err != nil {
		t.Fatal(err)
	}
	if err := a.sessions.Start(wire.SessionStarted{SessionID: sid, MachineID: machine, Agent: "codex", Vendor: "codex"}); err != nil {
		t.Fatal(err)
	}
	sess, _ := a.sessions.Get(sid)
	boundary, started := a.prepareTurnStarted(sid)
	if !started {
		t.Fatal("前置：应能开始一轮")
	}
	const detail = "The 'gpt-6.1-sol' model is not supported when using Codex with a ChatGPT account."
	frame := mustFrame(t, wire.TypeTurnDone, wire.TurnDone{
		SessionID: sid, RunID: sess.RunID, Generation: boundary.Generation,
		Code: wire.DSRErrorModelNotAvailableForAccount, Model: "gpt-6.1-sol", Detail: detail,
	})
	if err := a.applyReliableTurnDone(context.Background(), TerminalInboxEvent{MachineID: machine, DeliveryID: "dl-c1", SessionID: sid, Type: wire.TypeTurnDone, Frame: frame, ReceivedAt: time.Now()}); err != nil {
		t.Fatalf("turn.done 未被接受：%v", err)
	}
	got, ok := a.sessions.Get(sid)
	if !ok {
		t.Fatal("会话不见了")
	}
	if got.Phase != wire.PhaseTurnFailed {
		t.Fatalf("阶段应为 turn_failed，得 %q", got.Phase)
	}
	if got.PhaseFailure == nil {
		t.Fatal("阶段失败视图应带 model/detail（网页填 {model}、放详情），得 nil")
	}
	if got.PhaseFailure.Model != "gpt-6.1-sol" || got.PhaseFailure.Detail != detail {
		t.Fatalf("model/detail 没带到：%+v", got.PhaseFailure)
	}
}
