package relay

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

// Signals when wait_events has begun reading events, after its initial delivery check.
type waitEventsObservedLog struct {
	AgentEventLog
	reading chan struct{}
}

func (l waitEventsObservedLog) ListAgentEvents(ctx context.Context, owner string, since uint64, limit int) ([]AgentEvent, error) {
	select {
	case l.reading <- struct{}{}:
	default:
	}
	return l.AgentEventLog.ListAgentEvents(ctx, owner, since, limit)
}

func TestWaitEventsUserMessage(t *testing.T) {
	const hostID = "s-wait-user-message"
	caller := agentCredential{Owner: "alice", ID: "session:" + hostID, Source: "session", Scopes: agentScopes}
	type result struct {
		out any
		err error
	}
	wait := func(t *testing.T, a *App) <-chan result {
		t.Helper()
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		done := make(chan result, 1)
		go func() {
			out, err := a.agentToolCall(ctx, caller, sessiontools.WaitEvents, json.RawMessage(`{"wait_seconds":60,"kinds":["session.idle"]}`))
			done <- result{out, err}
		}()
		return done
	}
	send := func(t *testing.T, a *App, id string) {
		t.Helper()
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Set("actor", caller.Owner)
		c.Params = gin.Params{{Key: "id", Value: hostID}}
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/sessions/"+hostID+"/messages", strings.NewReader(`{"deliveryId":"`+id+`","text":"等一下，先看这条"}`))
		c.Request.Header.Set("Content-Type", "application/json")
		a.postSessionMessage(c)
		if w.Code != http.StatusAccepted {
			t.Fatalf("send user message: %d %s", w.Code, w.Body)
		}
	}
	ackWaiting := func(a *App, id, reason string) {
		a.noteSessionDelivered("M1", wire.TermDelivered{SessionID: hostID, DeliveryID: daemonDeliveryID(sessionDelivery{Owner: caller.Owner, SessionID: hostID, DeliveryID: id}), Outcome: wire.DeliverWaiting, Reason: reason})
	}
	assertWaiting := func(t *testing.T, a *App, id, reason string) {
		t.Helper()
		d, err := a.deliveries.lookup(context.Background(), caller.Owner, hostID, id)
		if err != nil || d.Outcome != wire.DeliverWaiting || d.Reason != reason || d.Text != "等一下，先看这条" {
			t.Fatalf("delivery %s should still be waiting (%s): %+v, %v", id, reason, d, err)
		}
	}
	assertWake := func(t *testing.T, done <-chan result, count int) {
		t.Helper()
		select {
		case got := <-done:
			page, _ := got.out.(map[string]any)
			if got.err != nil || page["userMessageWaiting"] != true || page["userMessageWaitingCount"] != count || page["timedOut"] != false {
				t.Fatalf("wait_events should report %d waiting user messages: %+v, %v", count, got.out, got.err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("wait_events did not return within 5 seconds for a waiting user message")
		}
	}
	for _, timing := range []string{"during-wait", "already-queued"} {
		t.Run(timing, func(t *testing.T) {
			a := newTestApp()
			runningTurn(t, a, hostID, "codex")
			if timing == "already-queued" {
				send(t, a, "first")
				ackWaiting(a, "first", wire.WaitTurn)
				send(t, a, "second")
				assertWaiting(t, a, "first", wire.WaitTurn)
				assertWaiting(t, a, "second", wire.WaitPrevious)
				assertWake(t, wait(t, a), 2)
				assertWaiting(t, a, "first", wire.WaitTurn)
				assertWaiting(t, a, "second", wire.WaitPrevious)
				return
			}
			reading := make(chan struct{}, 1)
			a.agentEvents = waitEventsObservedLog{AgentEventLog: a.agentEvents, reading: reading}
			done := wait(t, a)
			select {
			case <-reading:
			case <-time.After(5 * time.Second):
				t.Fatal("wait_events did not start reading")
			}
			send(t, a, "first")
			ackWaiting(a, "first", wire.WaitTurnNoInterject)
			assertWaiting(t, a, "first", wire.WaitTurnNoInterject)
			assertWake(t, done, 1)
			assertWaiting(t, a, "first", wire.WaitTurnNoInterject)
		})
	}
	t.Run("agent-message", func(t *testing.T) {
		a := newTestApp()
		runningTurn(t, a, hostID, "codex")
		seedTUISession(t, a, "M1", "s-member", "codex")
		_, err := a.queueSessionDelivery(context.Background(), caller.Owner, hostID, "from-agent", "等一下，先看这条", "mcp", nil, deliveryOpts{
			Origin: &wire.DeliveryOrigin{Kind: wire.OriginSession, SessionID: "s-member"},
		})
		if err != nil {
			t.Fatal(err)
		}
		ackWaiting(a, "from-agent", wire.WaitTurn)
		assertWaiting(t, a, "from-agent", wire.WaitTurn)
		out, err := a.agentToolCall(context.Background(), caller, sessiontools.WaitEvents, json.RawMessage(`{"wait_seconds":0}`))
		page, _ := out.(map[string]any)
		if err != nil || page["userMessageWaiting"] != nil || page["timedOut"] != true {
			t.Fatalf("agent delivery should leave wait_events waiting: %+v, %v", out, err)
		}
	})
}

// DSH（ACP）成员一轮结束 → 派出方 wait_events 必须收到一条。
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
	// 派出方用 wait_events（不是 list）读：cursor=0、只看这一个成员。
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
}
