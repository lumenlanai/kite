package relay

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

// DSH（ACP）成员一轮结束 → 派出方的成员事件里必须有一条。
// 现场： A3（XAB 00:23Z 收轮，主持 cursor 23806→23815 events=[]）。
// 回归验证：把 storeLoopSessionIdle 的落库去掉（或让 applyReliableTurnDone 在 ACP 分支提前返回）→ 这里红。
func TestDSHTurnDoneReachesDispatcherWaitEvents(t *testing.T) {
	const (
		machine = "m-dsh"
		owner   = "owner-1"
		hostID  = "s_11111111-1111-4111-8111-111111111111"
		member  = "s_22222222-2222-4222-8222-222222222222"
	)
	a := newTestApp()
	a.authn.Issue(machine, MachineScope{})
	a.authn.BindOwner(machine, owner)
	a.registry.Connect(machine, "host", "~/work", []AgentInfo{{Name: "deepseek", Installed: true, State: AgentIdle, RunIDEcho: true}}, MachineScope{})
	a.registry.SetDaemonVersion(machine, startRunIDEchoDaemon, "")

	// 主持自己的对话（派出方）。
	if _, _, err := a.sessions.prepareSession(wire.SessionStart{RequestedSessionID: hostID, MachineID: machine, Agent: "deepseek", StartedBy: "u"}, !a.agentEchoesRunID(machine, "deepseek")); err != nil {
		t.Fatal(err)
	}
	if err := a.sessions.Start(wire.SessionStarted{SessionID: hostID, MachineID: machine, Agent: "deepseek"}); err != nil {
		t.Fatal(err)
	}

	// 派出的 DSH 成员：ACP 承载，派发归属 = 主持的对话。
	a.sessions.NoteDispatch(member, sessionDispatch{BySession: hostID})
	prepared, _, err := a.sessions.prepareSession(wire.SessionStart{RequestedSessionID: member, MachineID: machine, Agent: "deepseek", StartedBy: "u", Transport: wire.SessionTransportACP}, !a.agentEchoesRunID(machine, "deepseek"))
	if err != nil {
		t.Fatal(err)
	}
	if err := a.sessions.Start(wire.SessionStarted{SessionID: member, MachineID: machine, Agent: "deepseek", Vendor: "deepseek-harness", Transport: wire.SessionTransportACP, RunID: prepared.RunID}); err != nil {
		t.Fatal(err)
	}
	memberSession, ok := a.sessions.Get(member)
	if !ok || memberSession.Transport != wire.SessionTransportACP {
		t.Fatalf("前置：成员应是 ACP 会话，得 %+v", memberSession)
	}
	if memberSession.DispatchedBySession != hostID {
		t.Fatalf("前置：派发归属应为 %s，得 %q", hostID, memberSession.DispatchedBySession)
	}

	// relay 签发的这一轮（与生产一样：首条送达先拿代际再下发）。
	boundary, started := a.prepareTurnStarted(member)
	if !started {
		t.Fatal("前置：就绪的成员应能开始一轮")
	}
	frame := mustFrame(t, wire.TypeTurnDone, wire.TurnDone{
		SessionID: member, RunID: memberSession.RunID, Generation: boundary.Generation, Code: "completed", Message: "做完了",
	})
	o, owned, oerr := lookupMachineOwner(a.authn, machine)
	t.Logf("owner=%q owned=%v err=%v sessRunID=%q frameRunID=%q gen=%q", o, owned, oerr, memberSession.RunID, phaseFrameRunID(frame), boundary.Generation)
	t.Logf("loopOwner=%q", a.loopOwnerOf(memberSession))
	inbox := TerminalInboxEvent{MachineID: machine, DeliveryID: "dl-dsh-turn-1", SessionID: member, Type: wire.TypeTurnDone, Frame: frame, ReceivedAt: time.Now()}
	if err := a.applyReliableTurnDone(context.Background(), inbox); err != nil {
		t.Fatalf("turn.done 未被接受：%v", err)
	}

	all, listErr := a.agentEvents.ListAgentEvents(context.Background(), owner, 0, 100)
	if listErr != nil {
		t.Fatalf("读事件流水失败：%v", listErr)
	}
	for _, ev := range all {
		t.Logf("事件流水：kind=%s session=%s cursor=%d payload=%s", ev.Kind, ev.SessionID, ev.Cursor, ev.Payload)
	}
	// 派出方按 cursor=0、只看这一个成员读。
	raw := json.RawMessage(`{"cursor":"0","sessionId":"` + member + `"}`)
	out, err := a.agentListMemberEvents(context.Background(), agentCredential{ID: "session:" + hostID, Owner: owner}, raw)
	if err != nil {
		t.Fatal(err)
	}
	page, _ := out.(map[string]any)
	events, _ := page["events"].([]map[string]any)
	// waitEventsResult 里 events 是 []map[string]any；拿不到时退回泛型断言。
	if events == nil {
		if list, ok := page["events"].([]any); ok {
			for _, item := range list {
				if m, ok := item.(map[string]any); ok {
					events = append(events, m)
				}
			}
		}
	}
	if len(events) != 1 {
		payload, _ := json.Marshal(page)
		t.Fatalf("派出方应收到 1 条事件，得 %d：%s", len(events), payload)
	}
	if got := events[0]["kind"]; got != sessiontools.EventSessionIdle {
		t.Fatalf("事件种类应为 %s，得 %v", sessiontools.EventSessionIdle, got)
	}
	if got := events[0]["sessionId"]; got != member {
		t.Fatalf("事件应来自成员 %s，得 %v", member, got)
	}
	detail, _ := events[0]["detail"].(map[string]any)
	if detail == nil {
		t.Fatalf("事件应带 detail（标题 / 机器 / 任务），得 %v", events[0])
	}

	// 成员用定时唤醒暂停：这一轮带一项挂着的唤醒，记成例行的「后台还在跑」，不当成停下、不叫醒派发者。
	if err := a.storeLoopSessionIdle(memberSession, "g-wakeup", "等 CI 出结果再看", wire.BackgroundTask{Type: "wakeup", Status: "pending", Description: "定时唤醒"}); err != nil {
		t.Fatal(err)
	}
	all, listErr = a.agentEvents.ListAgentEvents(context.Background(), owner, 0, 100)
	if listErr != nil {
		t.Fatalf("读事件流水失败：%v", listErr)
	}
	var kinds []string
	for _, ev := range all {
		if ev.SessionID == member && (ev.Kind == sessiontools.EventSessionIdle || ev.Kind == sessiontools.EventSessionBackground) {
			kinds = append(kinds, ev.Kind)
		}
	}
	if len(kinds) != 2 || kinds[0] != sessiontools.EventSessionIdle || kinds[1] != sessiontools.EventSessionBackground {
		t.Fatalf("挂着唤醒的一轮应记 %s、不再是 %s，成员事件序列 %v", sessiontools.EventSessionBackground, sessiontools.EventSessionIdle, kinds)
	}
}
