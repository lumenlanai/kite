package relay

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/internal/stagedq"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/kit/digest"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

// 送达核心流程：会话一轮在跑 → 消息入送达 → daemon 回 ready → relay 决定写不写。
// 生产 11-05：立即发送在这里被挡回最多 336 次直到 1 小时超时（relay 要求先能开新一轮）。

func termDelivers(dc *wsConn) []wire.TermDeliver {
	var out []wire.TermDeliver
	for _, f := range collectDaemonFrames(dc) {
		var td wire.TermDeliver
		if f.Type == wire.TypeTermDeliver && f.Decode(&td) == nil {
			out = append(out, td)
		}
	}
	return out
}

// runningTurn 起一个在跑的对话并开一轮，返回假 daemon 与这一轮的代际。
func runningTurn(t *testing.T, app *App, sid, vendor string) (*wsConn, string) {
	t.Helper()
	dc := seedOwnedMachine(app, "alice", "M1", "")
	// 生产 daemon 握手时声明的送达能力：能并入当前轮、能交给 Codex 原生排队。
	dc.termDeliverJoinCap, dc.termDeliverNativeQueueCap = true, true
	seedTUISession(t, app, "M1", sid, vendor)
	b, ok := app.prepareTurnStarted(sid)
	if !ok {
		t.Fatal("开不了第一轮")
	}
	if s, _ := app.sessions.Get(sid); s.Phase != wire.PhaseTurnRunning {
		t.Fatalf("phase=%q，夹具没进入一轮进行中", s.Phase)
	}
	termDelivers(dc)
	return dc, b.Generation
}

// sendAndReady 发一条消息并让 daemon 回 ready，返回之后 relay 发给 daemon 的帧。
func sendAndReady(t *testing.T, app *App, dc *wsConn, sid, id, whenBusy string) (sessionDelivery, []wire.TermDeliver) {
	t.Helper()
	d, err := app.queueSessionDelivery(context.Background(), "alice", sid, id, "插一句", "web", nil, deliveryOpts{WhenBusy: whenBusy})
	if err != nil {
		t.Fatal(err)
	}
	termDelivers(dc)
	app.noteSessionDelivered("M1", wire.TermDelivered{SessionID: sid, DeliveryID: daemonDeliveryID(d), Outcome: wire.DeliverReady})
	return d, termDelivers(dc)
}

// holdInHook 把一条立即发送推到「钩子待取」：ready → 带当前轮代际下发 → daemon 回 waiting_tool。
func holdInHook(t *testing.T, app *App, dc *wsConn, sid, id string) sessionDelivery {
	t.Helper()
	d, frames := sendAndReady(t, app, dc, sid, id, "interject")
	if len(frames) != 1 || frames[0].Generation == "" {
		t.Fatalf("立即发送应带当前轮代际下发：%+v", frames)
	}
	app.noteSessionDelivered("M1", wire.TermDelivered{SessionID: sid, DeliveryID: daemonDeliveryID(d), Generation: frames[0].Generation, Outcome: wire.DeliverWaiting, Reason: wire.WaitTool, Via: "hook"})
	got, _ := app.deliveries.lookup(context.Background(), "alice", sid, id)
	return got
}

func TestInterjectWhileTurnRunningWritesIntoCurrentTurn(t *testing.T) {
	for _, vendor := range []string{"claude-code", "codex"} {
		t.Run(vendor, func(t *testing.T) {
			app := newTestApp()
			dc, gen := runningTurn(t, app, "s-"+vendor, vendor)
			d, frames := sendAndReady(t, app, dc, "s-"+vendor, "d1", "interject")
			if len(frames) != 1 || frames[0].Generation != gen {
				t.Fatalf("立即发送必须带当前一轮的代际写下去，got %+v", frames)
			}
			// 并入的消息写失败：只结这一条，正在跑的那一轮不能被写成结束。
			app.noteSessionDelivered("M1", wire.TermDelivered{SessionID: d.SessionID, DeliveryID: daemonDeliveryID(d), Generation: gen, Outcome: wire.DeliverFailed, Reason: "paste_failed"})
			if s, _ := app.sessions.Get(d.SessionID); s.Phase != wire.PhaseTurnRunning || s.PhaseGeneration != gen {
				t.Fatalf("并入失败把当前轮写成了 phase=%q gen=%q", s.Phase, s.PhaseGeneration)
			}
			d2, _ := sendAndReady(t, app, dc, d.SessionID, "d2", "interject")
			app.noteSessionDelivered("M1", wire.TermDelivered{SessionID: d2.SessionID, DeliveryID: daemonDeliveryID(d2), Generation: gen, Outcome: wire.DeliverNotConfirmed, Reason: "echo_mismatch"})
			app.deliveries.now = func() time.Time { return time.Now().Add(2 * sessionDeliveryReplayWindow) }
			app.expireUnconfirmedTurns(context.Background())
			restarted := newTestApp()
			restarted.sessions = NewSessionStore(200, app.sessions.repo)
			if err := restarted.sessions.Hydrate(); err != nil {
				t.Fatal(err)
			}
			restarted.deliveries = app.deliveries
			restarted.expireUnconfirmedTurns(context.Background())
			for _, a := range []*App{app, restarted} {
				if s, ok := a.sessions.Get(d.SessionID); !ok || s.Phase != wire.PhaseTurnRunning {
					t.Fatalf("并入未确认结束了轮次：%+v", s)
				}
				if _, done, err := a.sessions.TurnDoneByGeneration(d.SessionID, gen); err != nil || done {
					t.Fatalf("并入未确认写了 turn.done: %v %v", done, err)
				}
			}
		})
	}
	// 钩子待取的行：退回的中间回执只清借来的代际，原因与版本不变；重投不再带旧代际；别的等待原因照常改写（I4、H1）。
	app := newTestApp()
	dc, holdGen := runningTurn(t, app, "s-hold", "claude-code")
	held := holdInHook(t, app, dc, "s-hold", "h1")
	note := func(reason string) sessionDelivery {
		app.noteSessionDelivered("M1", wire.TermDelivered{SessionID: "s-hold", DeliveryID: daemonDeliveryID(held), Outcome: wire.DeliverWaiting, Reason: reason})
		got, _ := app.deliveries.lookup(context.Background(), "alice", "s-hold", "h1")
		return got
	}
	if got := note(wire.WaitTurn); got.Generation != "" || got.Reason != wire.WaitTool || got.Revision != held.Revision {
		t.Fatalf("中间回执只该清掉借来的代际：%+v", got)
	}
	termDelivers(dc)
	app.sendSessionDelivery(context.Background(), held)
	if frames := termDelivers(dc); len(frames) != 1 || frames[0].Generation != "" {
		t.Fatalf("重投不能再带旧代际：%+v", frames)
	}
	if got := note(wire.WaitAnswer); got.Reason != wire.WaitAnswer || got.Generation != "" {
		t.Fatalf("别的等待原因应照常改写：%+v", got)
	}
	// 确认框自己关掉、这一轮随后结束：对话回到空闲，停在「等你先回答」的那条接着发。
	app.handleDaemonFrame("M1", mustFrame(t, wire.TypeSessionBlocked, wire.SessionBlocked{SessionID: "s-hold", Blocked: true, Tool: "Bash", Source: "vendor-hook"}))
	app.handleDaemonFrame("M1", mustFrame(t, wire.TypeSessionBlocked, wire.SessionBlocked{SessionID: "s-hold", Source: "turn-ended"}))
	app.handleDaemonFrame("M1", mustFrame(t, wire.TypeTurnDone, wire.TurnDone{SessionID: "s-hold", Generation: holdGen, Code: "completed"}))
	if s, _ := app.sessions.Get("s-hold"); s.Phase != wire.PhaseReady {
		t.Fatalf("这一轮结束后对话应回到空闲，phase=%q", s.Phase)
	}
	if frames := termDelivers(dc); len(frames) != 1 || frames[0].DeliveryID != daemonDeliveryID(held) || frames[0].Generation != "" {
		t.Fatalf("排着的那条应恰好再发一次：%+v", frames)
	}
}

func TestInterjectIsNotHeldBehindNativeQueuedMessage(t *testing.T) {
	app := newTestApp()
	dc, gen := runningTurn(t, app, "s-codex", "codex")
	app.registry.ApplyReportedAgents("M1", []AgentInfo{
		{Name: "codex", Vendor: "codex", Installed: true, Caps: &wire.AgentCaps{SendNowMode: "join"}},
		{Name: "claude-code", Vendor: "claude-code", Installed: true, Caps: &wire.AgentCaps{SendNowMode: "terminal_queue"}},
	}, MachineScope{})
	codex := Session{MachineID: "M1", Vendor: "codex"}
	claude := Session{MachineID: "M1", Vendor: "claude-code"}
	previous, frames := sendAndReady(t, app, dc, "s-codex", "q1", "queue")
	if len(frames) != 1 {
		t.Fatalf("普通消息应下发：%+v", frames)
	}
	app.noteSessionDelivered("M1", wire.TermDelivered{SessionID: "s-codex", DeliveryID: daemonDeliveryID(previous), Generation: gen, Outcome: wire.DeliverWritten, Reason: "native_queued"})
	previous, err := app.deliveries.lookup(context.Background(), "alice", "s-codex", "q1")
	if err != nil || app.queuedUntilOf(previous, codex) != "turn_end" || app.queuedUntilOf(previous, claude) != "tool" {
		t.Fatalf("原生排队送达时间不符：%+v err=%v", previous, err)
	}
	interject := previous
	interject.WhenBusy = "interject"
	// codex 的「立即发送」进它自己的排队，这一轮结束后单独发出；Claude 在工具调用的间隙并进当前一轮。
	if app.queuedUntilOf(interject, codex) != "turn_end" || app.queuedUntilOf(interject, claude) != "tool" {
		t.Fatal("立即发送的送达时机不符")
	}
	interject.Outcome = wire.DeliverDelivered
	if app.queuedUntilOf(interject, codex) != "" {
		t.Fatal("已送达消息不能带 queuedUntil")
	}
	next, frames := sendAndReady(t, app, dc, "s-codex", "d2", "interject")
	if len(frames) != 1 || frames[0].DeliveryID != daemonDeliveryID(next) {
		t.Fatalf("立即发送不应等待原生排队：%+v", frames)
	}
	got, err := app.deliveries.lookup(context.Background(), "alice", "s-codex", "d2")
	if err != nil || got.Reason == wire.WaitPrevious || got.Reason == wire.WaitTurnNoInterject {
		t.Fatalf("立即发送被错误阻塞：%+v err=%v", got, err)
	}
	// 头一条停在钩子手里：后面的立即发送照常下发（holdInHook 里断言），排队消息仍等前一条；对头一条重投不改写它（I7、L3）。
	hook := newTestApp()
	hdc, _ := runningTurn(t, hook, "s-hook", "claude-code")
	head := holdInHook(t, hook, hdc, "s-hook", "h1")
	holdInHook(t, hook, hdc, "s-hook", "h2")
	if _, err := hook.queueSessionDelivery(context.Background(), "alice", "s-hook", "q1", "排队", "web", nil, deliveryOpts{WhenBusy: "queue"}); err != nil {
		t.Fatal(err)
	}
	hook.sendSessionDelivery(context.Background(), head)
	for id, want := range map[string]string{"q1": wire.WaitPrevious, "h1": wire.WaitTool} {
		if row, _ := hook.deliveries.lookup(context.Background(), "alice", "s-hook", id); row.Reason != want {
			t.Fatalf("%s 应为 %s：%+v", id, want, row)
		}
	}
}

func TestSessionDraftListSkipsBlankAndOtherOwners(t *testing.T) {
	dsn := mysqlDSN(t)
	pg, done := openTestMySQL(t, dsn)
	defer done()
	store := newSessionDeliveryStore(pg.db)
	ctx := context.Background()
	owner := "dq-drafts-" + time.Now().Format("20060102150405.000000000")
	other := owner + "-other"
	for _, row := range []struct{ owner, sid, text string }{{owner, "blank", "   "}, {owner, "valid", "draft"}, {other, "private", "secret"}} {
		if _, err := store.putDraft(ctx, row.owner, row.sid, sessionDraft{Text: row.text}, 0); err != nil {
			t.Fatal(err)
		}
	}
	d, err := store.putDraft(ctx, owner, "valid", sessionDraft{Text: "updated"}, 1)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := store.nonBlankDrafts(ctx, owner)
	if err != nil || len(rows) != 1 || rows[0].SessionID != "valid" || rows[0].Rev != d.Rev {
		t.Fatalf("草稿列表不符：%+v err=%v", rows, err)
	}
	recent, err := store.recentNonBlankDraftSessions(ctx, d.UpdatedAt.Add(-time.Minute))
	if err != nil || recent["valid"].IsZero() || recent["private"].IsZero() || !recent["blank"].IsZero() {
		t.Fatalf("upgrade draft refill (MySQL): %+v %v", recent, err)
	}
	newer, err := store.recentNonBlankDraftSessions(ctx, d.UpdatedAt.Add(time.Second))
	if err != nil || !newer["valid"].IsZero() {
		t.Fatalf("upgrade draft refill ignored timestamp cutoff: %+v %v", newer, err)
	}

}

// 普通发送遇上这一轮在跑（受理时空着、握手时对方刚开了新一轮）：两家都写进终端排队，不在服务端扣着。
func TestQueuedSendWhileTurnRunning(t *testing.T) {
	t.Run("native_turn_stages_web_message", func(t *testing.T) {
		app := newTestApp()
		seedOwnedMachine(app, "alice", "M1", "")
		const sid = "s_11111111-1111-4111-8111-111111111125"
		prepared, _, err := app.sessions.prepareSession(wire.SessionStart{RequestedSessionID: sid, MachineID: "M1", Agent: "claude", Workspace: "~/work", StartedBy: "alice"}, false)
		if err != nil {
			t.Fatal(err)
		}
		if err := app.sessions.Start(wire.SessionStarted{SessionID: sid, MachineID: "M1", Agent: "claude", Vendor: "claude-code", Workspace: "~/work", TUI: true, StartedBy: "alice", RunID: prepared.RunID}); err != nil {
			t.Fatal(err)
		}
		s, _ := app.sessions.Get(sid)
		gen, err := wire.DaemonGeneration(s.ID, 1)
		if err != nil {
			t.Fatal(err)
		}
		frame := mustFrame(t, wire.TypeTurnStarted, wire.TurnStarted{SessionID: s.ID, RunID: prepared.RunID, Generation: gen})
		if err := app.applyArbiterTurnStarted(context.Background(), TerminalInboxEvent{MachineID: "M1", Frame: frame, SessionID: s.ID, Type: wire.TypeTurnStarted, ReceivedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
		out, staged, err := app.admitQueuedSend(context.Background(), s.ID, nil, stagedq.Message{ID: "native-web", Text: "wait until done", Owner: "alice", At: time.Now().UnixMilli(), Source: "web"}, true, nil)
		if err != nil || !staged || !out.OK || len(out.List.Items) != 1 {
			t.Fatalf("web not staged during native turn: %+v staged=%v err=%v", out, staged, err)
		}
	})
	// 上一句确认送到后，排着的下一句马上发：全程只走 noteSessionDelivered，不跑扫描。
	for _, vendor := range []string{"codex", "claude-code"} {
		for _, tc := range []struct{ name, head, next string }{
			{"delivered_after_written", "interject", "queue"}, // 网页排队：已写入时规则还不放行
			{"delivered_only", "interject", "queue"},
			{"written_releases_interject", "queue", "interject"},
			{"turn_still_running", "queue", "interject"},
			{"confirm_meets_creator_and_scan", "interject", "queue"},
		} {
			t.Run(tc.name+"/"+vendor, func(t *testing.T) {
				ctx := context.Background()
				app := newTestApp()
				dc := seedOwnedMachine(app, "alice", "M1", "")
				const sid = "s-next"
				seedTUISession(t, app, "M1", sid, vendor)
				seedTUISession(t, app, "M1", "s-host", vendor)
				head, frames := sendAndReady(t, app, dc, sid, "head", tc.head)
				if len(frames) != 1 || frames[0].Generation == "" {
					t.Fatalf("上一句应开一轮：%+v", frames)
				}
				gen := frames[0].Generation
				turnDone := func() {
					t.Helper()
					if err := app.phaseTurnDone(wire.TurnDone{SessionID: sid, Generation: gen, Code: "completed"}); err != nil {
						t.Error(err)
					}
				}
				receipt := func(outcome string) {
					app.noteSessionDelivered("M1", wire.TermDelivered{SessionID: sid, DeliveryID: daemonDeliveryID(head), Generation: gen, Outcome: outcome})
				}
				send := func() {
					t.Helper()
					if _, err := app.queueSessionDelivery(ctx, "alice", sid, "next", "下一句", "mcp", nil, deliveryOpts{WhenBusy: tc.next, Origin: &wire.DeliveryOrigin{Kind: wire.OriginSession, SessionID: "s-host"}}); err != nil {
						t.Error(err)
					}
				}
				row := func() sessionDelivery {
					t.Helper()
					d, err := app.deliveries.lookup(ctx, "alice", sid, "next")
					if err != nil {
						t.Fatal(err)
					}
					return d
				}
				events := func() int {
					t.Helper()
					all, err := app.agentEvents.ListAgentEvents(ctx, "alice", 0, 200)
					if err != nil {
						t.Fatal(err)
					}
					return len(all)
				}
				expect := func(step string, want int) []wire.TermDeliver {
					t.Helper()
					got := termDelivers(dc)
					if len(got) != want {
						t.Fatalf("%s：应下发 %d 帧，got %+v", step, want, got)
					}
					return got
				}
				switch tc.name {
				case "turn_still_running":
					send()
					expect("上一句没写完", 0)
					receipt(wire.DeliverWritten)
					expect("轮次还在跑时已写入", 0)
					return
				case "confirm_meets_creator_and_scan":
					// 时钟每读一次前进 11 秒，超过最长重发间隔：扫描看到下一句时总是到点了。
					base, ticks := time.Now(), atomic.Int64{}
					app.deliveries.now = func() time.Time { return base.Add(time.Duration(ticks.Add(1)) * 11 * time.Second) }
					scan := func() { app.retrySessionDeliveryPage(ctx, "") }
					var wg sync.WaitGroup
					for _, f := range []func(){turnDone, send, func() { receipt(wire.DeliverDelivered) }, scan} {
						wg.Add(1)
						go func() { defer wg.Done(); f() }()
					}
					wg.Wait()
					id := daemonDeliveryID(row())
					// 只留下一句的握手帧；扫描抢在回执前重发上一句的帧不算。
					handshakes := func() (out []wire.TermDeliver) {
						t.Helper()
						for _, f := range termDelivers(dc) {
							if f.DeliveryID == daemonDeliveryID(head) {
								continue
							}
							if f.DeliveryID != id || f.Generation != "" {
								t.Fatalf("多发了别的消息：%+v", f)
							}
							out = append(out, f)
						}
						return out
					}
					sent := handshakes()
					scan()
					scanned := handshakes()
					if len(scanned) != 1 {
						t.Fatalf("扫描应发出下一句：%+v", scanned)
					}
					// 重复下发的帧同一个编号、只签发一个轮次标记，电脑端按编号只写一遍。
					marks := map[string]bool{}
					for range append(sent, scanned...) {
						app.noteSessionDelivered("M1", wire.TermDelivered{SessionID: sid, DeliveryID: id, Outcome: wire.DeliverReady})
						for _, marked := range termDelivers(dc) {
							if marked.DeliveryID != id || marked.Generation == "" {
								t.Fatalf("带标记的帧应是下一句：%+v", marked)
							}
							marks[marked.Generation] = true
						}
					}
					if len(marks) != 1 {
						t.Fatalf("应只开一轮：%v", marks)
					}
					return
				}
				turnDone()
				send()
				expect("上一句还没结果", 0)
				switch tc.name {
				case "delivered_after_written":
					before, seen := row(), events()
					receipt(wire.DeliverWritten)
					expect("已写入但规则还要等", 0)
					if after := row(); after.State != before.State || after.Outcome != before.Outcome || after.Reason != before.Reason || after.Revision != before.Revision || events() != seen {
						t.Fatalf("已写入时下一句不该有任何变化：%+v -> %+v events %d -> %d", before, after, seen, events())
					}
					receipt(wire.DeliverDelivered)
				case "delivered_only":
					receipt(wire.DeliverDelivered)
				default:
					receipt(wire.DeliverWritten)
				}
				if got := expect("确认送到后", 1); got[0].DeliveryID != daemonDeliveryID(row()) {
					t.Fatalf("发错了：%+v", got)
				}
				if tc.name == "written_releases_interject" {
					receipt(wire.DeliverWritten)
					expect("重复的已写入", 0)
				}
				receipt(wire.DeliverDelivered)
				receipt(wire.DeliverDelivered)
				expect("之后的回执", 0)
			})
		}
	}
	for _, vendor := range []string{"codex", "claude-code"} {
		app := newTestApp()
		dc, gen := runningTurn(t, app, "s-"+vendor, vendor)
		d, frames := sendAndReady(t, app, dc, "s-"+vendor, "q1", "queue")
		if len(frames) != 1 || frames[0].Generation != gen || frames[0].WhenBusy != "queue" {
			t.Fatalf("%s 普通发送应并入当前轮写进终端排队，got %+v", vendor, frames)
		}
		if got, _ := app.deliveries.lookup(context.Background(), "alice", d.SessionID, "q1"); got.Outcome == wire.DeliverWaiting && got.Reason == wire.WaitTurn {
			t.Fatalf("%s 不应再有服务端扣着的 waiting_turn：%s/%s", vendor, got.Outcome, got.Reason)
		}
		// C6：经 send_session_message 的 waitTurnEnd 暂存，回执照实报列表状态；列表停住那一刻发件方收到通知。
		sid := "s-" + vendor
		seedTUISession(t, app, "M1", "s-host", vendor)
		host := withSessionToolAgent(context.Background(), localSessionAgent("alice", "s-host"))
		stage := func(id string) map[string]any {
			t.Helper()
			raw, _ := json.Marshal(map[string]any{"sessionId": sid, "deliveryId": id, "text": "等这一轮结束再说", "waitTurnEnd": true, "idempotencyKey": id})
			out, err := app.sessionToolWrite(host, "alice", sessiontools.Send, raw)
			if err != nil {
				t.Fatal(err)
			}
			res, _ := out.(map[string]any)
			if res["receipt"] != "staged" {
				t.Fatalf("%s 对方在跑一轮，waitTurnEnd 应暂存：%+v", vendor, out)
			}
			return res
		}
		if res := stage("c6-auto"); res["mode"] != wire.StagedModeAuto || !strings.Contains(res["note"].(string), "一轮结束逐条送出") {
			t.Fatalf("%s 逐条送出时回执：%+v", vendor, res)
		}
		heldNotices := func() []AgentEvent {
			all, err := app.agentEvents.ListAgentEvents(context.Background(), "alice", 0, 200)
			if err != nil {
				t.Fatal(err)
			}
			var out []AgentEvent
			for _, ev := range all {
				if ev.Kind == sessiontools.EventSessionNotice && eventDetail(ev)["reason"] == "staged_held" {
					out = append(out, ev)
				}
			}
			return out
		}
		app.stagedSessionResumed(sid) // 续上：列表停住（三态不变）
		heldAt, err := app.stagedDo(context.Background(), sid, stagedq.Op{Kind: stagedq.OpExpire}, nil)
		if err != nil {
			t.Fatal(err)
		}
		res := stage("c6-held")
		if res["mode"] != wire.StagedModeHeld || strings.Contains(res["note"].(string), "一轮结束逐条送出") {
			t.Fatalf("%s 列表停着时回执仍说会逐条送出：%+v", vendor, res)
		}
		got := heldNotices()
		if len(got) != 1 {
			t.Fatalf("%s 列表停住应给发件方发一条通知，got %d", vendor, len(got))
		}
		detail := eventDetail(got[0])
		if got[0].SessionID != sid || got[0].DispatcherSession != "s-host" || detail["targetSessionId"] != sid || detail["count"] != float64(1) || detail["trigger"] != "session_resumed" {
			t.Fatalf("%s 停住通知：session=%s dispatcher=%s detail=%+v", vendor, got[0].SessionID, got[0].DispatcherSession, detail)
		}
		if !app.memberEventVisible(localSessionAgent("alice", "s-host"), got[0]) {
			t.Fatalf("%s 停住通知发件方读不到", vendor)
		}
		app.noticeStagedHeld(sid, stagedq.OpSessionResume, heldAt.List) // 同一次停住再来一遍（重放）
		if n := len(heldNotices()); n != 1 {
			t.Fatalf("%s 同一版本的停住只应通知一次，got %d", vendor, n)
		}
	}
}

// 网页上忙时发出的消息进暂存列表；在列表里点「立即发送」的那一条必须按插话送（用户 11-06 亲历被挡），
// 写进终端排队、不打断这一轮：不下发停止（C3，两家各一行）。
func TestStagedInsertNowSendsAsInterject(t *testing.T) {
	for _, vendor := range []string{"claude-code", "codex"} {
		app := newTestApp()
		dc, _ := runningTurn(t, app, "s1", vendor)
		ctx := context.Background()
		at := app.staged.nowMs() - 60_000
		out, err := app.stagedDo(ctx, "s1", stagedq.Op{Kind: stagedq.OpStage, Message: stagedq.Message{ID: "m1", Text: "插一句", At: at, Owner: "alice", Source: "web", ExpandMentions: true}}, nil)
		if err != nil || !out.OK {
			t.Fatalf("%s 忙时应进暂存：%+v err=%v", vendor, out, err)
		}
		rev := out.List.Rev
		clicked := time.Now()
		if _, err := app.stagedDo(ctx, "s1", stagedq.Op{Kind: stagedq.OpInsertNow, Rev: &rev, ID: "m1"}, nil); err != nil {
			t.Fatal(err)
		}
		d, err := app.deliveries.lookup(ctx, "alice", "s1", "m1")
		if err != nil {
			t.Fatal(err)
		}
		if d.State == "failed" {
			t.Fatalf("%s 暂存那条没送出去就结案了：%s/%s", vendor, d.Outcome, d.Reason)
		}
		if d.WhenBusy != "interject" {
			t.Fatalf("%s 立即发送的那一条按 %q 送出", vendor, d.WhenBusy)
		}
		// 一小时截止仍从进排队条那刻起算；交出的时刻单独记（对话里的气泡按它排位）。
		if !d.CreatedAt.Equal(time.UnixMilli(at)) || d.SentAt == nil || d.SentAt.Before(clicked) {
			t.Fatalf("%s 立即发送：createdAt=%v 应是排队时刻 %v，sentAt=%v 不应早于点击 %v", vendor, d.CreatedAt, time.UnixMilli(at), d.SentAt, clicked)
		}
		for _, f := range collectDaemonFrames(dc) {
			if f.Type == wire.TypeSessionStop {
				t.Fatalf("%s 立即发送不打断这一轮，却下发了停止", vendor)
			}
		}
		// Exercise the MCP response while the daemon has not acknowledged
		// submission; only its eventual result may produce written.
		app.noteSessionDelivered("M1", wire.TermDelivered{SessionID: "s1", DeliveryID: daemonDeliveryID(d), Outcome: wire.DeliverReady})
		d, _ = app.deliveries.lookup(ctx, "alice", "s1", "m1")
		app.noteSessionDelivered("M1", wire.TermDelivered{SessionID: "s1", DeliveryID: daemonDeliveryID(d), Generation: d.Generation, Outcome: wire.DeliverWritten, Reason: "native_queued"})
		termDelivers(dc)
		out, err = app.stagedDo(ctx, "s1", stagedq.Op{Kind: stagedq.OpStage, Message: stagedq.Message{ID: "m2", Text: "MCP receipt", Owner: "alice", At: app.staged.nowMs(), Source: "mcp"}}, nil)
		if err != nil || !out.OK {
			t.Fatalf("stage m2: %+v %v", out, err)
		}
		rev = out.List.Rev
		result := make(chan any, 1)
		failure := make(chan error, 1)
		go func() {
			raw := json.RawMessage(fmt.Sprintf(`{"sessionId":"s1","messageId":"m2","rev":%d,"idempotencyKey":"insert-m2"}`, rev))
			res, err := app.sessionToolWrite(ctx, "alice", sessiontools.SendStagedNow, raw)
			if err != nil {
				failure <- err
			} else {
				result <- res
			}
		}()
		var sent wire.TermDeliver
		for sent.DeliveryID == "" {
			select {
			case msg := <-dc.send:
				if msg.json.Type == wire.TypeTermDeliver {
					_ = msg.json.Decode(&sent)
				}
			case err := <-failure:
				t.Fatal(err)
			case <-time.After(time.Second):
				t.Fatal("m2 not dispatched")
			}
		}
		pending, _ := app.deliveries.lookup(ctx, "alice", "s1", "m2")
		if sent.DeliveryID != daemonDeliveryID(pending) {
			t.Fatalf("unexpected dispatch: %+v", sent)
		}
		select {
		case early := <-result:
			t.Fatalf("acknowledged before daemon: %+v", early)
		case err := <-failure:
			t.Fatal(err)
		default:
		}
		app.noteSessionDelivered("M1", wire.TermDelivered{SessionID: "s1", DeliveryID: daemonDeliveryID(pending), Outcome: wire.DeliverReady})
		pending, _ = app.deliveries.lookup(ctx, "alice", "s1", "m2")
		app.noteSessionDelivered("M1", wire.TermDelivered{SessionID: "s1", DeliveryID: daemonDeliveryID(pending), Generation: pending.Generation, Outcome: wire.DeliverNotConfirmed, Reason: "echo_mismatch"})
		select {
		case got := <-result:
			res := got.(map[string]any)
			if res["status"] != "not_confirmed" || res["receipt"] != "not_confirmed" || res["deliveryId"] != "m2" || res["reason"] != "echo_mismatch" || res["note"] != nil {
				t.Fatalf("false receipt: %+v", res)
			}
		case err := <-failure:
			t.Fatal(err)
		case <-time.After(time.Second):
			t.Fatal("receipt not returned")
		}
	}

	// 用户命令（X1）：忙时在排队条里点「立即发送」，命令不并入这一轮、落「只能排在这一轮之后」，一个字节都不写；
	// 这一轮结束后才按 shell 类别发下去（开新一轮，带轮次标记，不并入）。
	app := newTestApp()
	dc, _ := runningTurn(t, app, "s1", "claude-code")
	dc.termDeliverShellCap = true
	ctx := context.Background()
	out, err := app.stagedDo(ctx, "s1", stagedq.Op{Kind: stagedq.OpStage, Message: stagedq.Message{ID: "sh1", Text: "!ls", At: app.staged.nowMs(), Owner: "alice", Source: "web", ExpandMentions: true}}, nil)
	if err != nil || !out.OK {
		t.Fatalf("忙时命令应进暂存：%+v err=%v", out, err)
	}
	rev := out.List.Rev
	if _, err := app.stagedDo(ctx, "s1", stagedq.Op{Kind: stagedq.OpInsertNow, Rev: &rev, ID: "sh1"}, nil); err != nil {
		t.Fatal(err)
	}
	cmd, err := app.deliveries.lookup(ctx, "alice", "s1", "sh1")
	if err != nil {
		t.Fatal(err)
	}
	if frames := termDelivers(dc); len(frames) != 1 || frames[0].Kind != wire.DeliverKindShell || frames[0].Join {
		t.Fatalf("命令的握手帧应是 shell 且不并入：%+v", frames)
	}
	app.noteSessionDelivered("M1", wire.TermDelivered{SessionID: "s1", DeliveryID: daemonDeliveryID(cmd), Outcome: wire.DeliverReady})
	if frames := termDelivers(dc); len(frames) != 0 {
		t.Fatalf("命令不并入这一轮：握手回 ready 后不该再写任何字节：%+v", frames)
	}
	if got, _ := app.deliveries.lookup(ctx, "alice", "s1", "sh1"); got.Outcome != wire.DeliverWaiting || got.Reason != wire.WaitTurnNoInterject {
		t.Fatalf("命令应落「只能排在这一轮之后」：%s/%s", got.Outcome, got.Reason)
	}
	s, _ := app.sessions.Get("s1")
	done := wire.TurnDone{SessionID: "s1", Generation: s.PhaseGeneration, Code: "completed"}
	app.sessions.Append("s1", mustFrame(t, wire.TypeTurnDone, done))
	if err := app.phaseTurnDone(done); err != nil {
		t.Fatal(err)
	}
	if frames := termDelivers(dc); len(frames) != 1 || frames[0].Kind != wire.DeliverKindShell || frames[0].Generation != "" {
		t.Fatalf("这一轮结束后应恰好再发一帧 shell 握手：%+v", frames)
	}
	app.noteSessionDelivered("M1", wire.TermDelivered{SessionID: "s1", DeliveryID: daemonDeliveryID(cmd), Outcome: wire.DeliverReady})
	if frames := termDelivers(dc); len(frames) != 1 || frames[0].Kind != wire.DeliverKindShell || frames[0].Generation == "" || frames[0].Join || frames[0].NativeQueue {
		t.Fatalf("握手通过后命令应开新一轮、带轮次标记、不并入：%+v", frames)
	}
}

// 用户在对话里运行的命令（判据 C5）：只有用户本人（来源 web）发的单行 `!命令`、这一家支持、这台 daemon 声明了能力，
// 才按 shell 类别下发；来源是 MCP 的同一正文、daemon 没声明能力的，都按普通消息发，没有任何参数能改变这一点。
func TestUserShellDeliveryIsSentAsShellKind(t *testing.T) {
	for _, tc := range []struct {
		name, source, vendor, text string
		cap                        bool
		kind                       string
	}{
		{"web 的命令", "web", "claude-code", "!ls", true, wire.DeliverKindShell},
		{"mcp 来源的同一正文是普通消息", "mcp", "claude-code", "!ls", true, wire.DeliverKindMessage},
		{"daemon 没声明能力位", "web", "claude-code", "!ls", false, wire.DeliverKindMessage},
		{"这一家不支持", "web", "codex", "!ls", true, wire.DeliverKindMessage},
		{"多行不是命令", "web", "claude-code", "!ls\n!pwd", true, wire.DeliverKindMessage},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := newTestApp()
			dc := seedOwnedMachine(app, "alice", "M1", "")
			dc.termDeliverShellCap = tc.cap
			seedTUISession(t, app, "M1", "s1", tc.vendor)
			d, err := app.queueSessionDelivery(context.Background(), "alice", "s1", "d1", tc.text, tc.source, nil, deliveryOpts{WhenBusy: "queue"})
			if err != nil {
				t.Fatal(err)
			}
			if frames := termDelivers(dc); len(frames) != 1 || frames[0].Kind != tc.kind {
				t.Fatalf("握手帧类别应是 %q：%+v", tc.kind, frames)
			}
			app.noteSessionDelivered("M1", wire.TermDelivered{SessionID: "s1", DeliveryID: daemonDeliveryID(d), Outcome: wire.DeliverReady})
			frames := termDelivers(dc)
			if len(frames) != 1 || frames[0].Kind != tc.kind || frames[0].Generation == "" || frames[0].Join {
				t.Fatalf("写入帧应是 %q、带轮次标记、不并入：%+v", tc.kind, frames)
			}
			if tc.kind == wire.DeliverKindShell && frames[0].NativeQueue {
				t.Fatalf("命令不走原生排队：%+v", frames[0])
			}
		})
	}
}

// 用户本人答复了主对话的待决项：主对话一轮正在跑（Claude 一样），答复当场写进终端，不等这一轮结束（用户 11-06）。
func TestDecisionAnswerWhileTurnRunningWritesIntoCurrentTurn(t *testing.T) {
	app := newTestApp()
	dc, gen := runningTurn(t, app, "s-host", "claude-code")
	ctx := context.Background()
	if _, _, err := app.decisions.CreateDecision(ctx, AgentDecision{ID: "dec-1", Owner: "alice", MachineID: "M1", SessionID: "s-host", Question: "先做哪个？", Options: []string{"甲", "乙"}, Persistent: true, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := app.finishDecision(ctx, "alice", "dec-1", decisionAnswered, "甲", "alice", "web"); err != nil || !ok {
		t.Fatalf("答复失败 ok=%v err=%v", ok, err)
	}
	d, err := app.deliveries.lookup(ctx, "alice", "s-host", "decision:dec-1")
	if err != nil {
		t.Fatal(err)
	}
	if d.WhenBusy != "interject" {
		t.Fatalf("答复按 %q 送出，会等这一轮结束", d.WhenBusy)
	}
	termDelivers(dc)
	app.noteSessionDelivered("M1", wire.TermDelivered{SessionID: "s-host", DeliveryID: daemonDeliveryID(d), Outcome: wire.DeliverReady})
	if frames := termDelivers(dc); len(frames) != 1 || frames[0].Generation != gen {
		t.Fatalf("答复必须带当前一轮的代际当场写下去，got %+v", frames)
	}
}

// #14：发卡的结局记成事件，先 answered 再 settled；发起方自己撤回的卡不为它记事件。
func TestApprovalCardEventsAnsweredThenSettled(t *testing.T) {
	const owner, sid = "alice", "s-host"
	app := newTestApp()
	runningTurn(t, app, sid, "claude-code")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	now := time.Now()
	task := AgentTask{ID: "tk_cards", Owner: owner, MainSessionID: sid, Codename: "cards", State: actionStateActive, CreatedAt: now, UpdatedAt: now}
	if err := app.tasks.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	if ok, err := app.sessions.SetTask(sid, task.ID, taskRoleMain); !ok || err != nil {
		t.Fatalf("bind host: %v, %v", ok, err)
	}
	caller := agentCredential{Owner: owner, ID: "session:" + sid, Source: "session", Scopes: agentScopes}
	if _, err := app.dispatchPolicies.put(ctx, owner, 0, dispatchPolicy{Tiers: []dispatchTier{{Key: "design", Agent: "claude", Model: "claude-sonnet-5-5", Effort: "medium"}}}, "fixture"); err != nil {
		t.Fatal(err)
	}
	issue := func(effort string) string {
		t.Helper()
		current, _ := app.dispatchPolicies.get(ctx, owner)
		raw, _ := json.Marshal(map[string]any{"expectedRevision": current.Revision, "policy": dispatchPolicy{Tiers: []dispatchTier{{Key: "design", Agent: "claude", Model: "claude-sonnet-5-5", Effort: effort}}}})
		out, err := app.agentToolCall(ctx, caller, sessiontools.UpdateDispatchPolicy, raw)
		card, _ := decodeJournalResult(out)["decisionId"].(string)
		if err != nil || !isApprovalRef(card) {
			t.Fatalf("policy card: %v %v", out, err)
		}
		return card
	}
	kinds := func(card string) []string {
		t.Helper()
		events, err := app.agentEvents.ListAgentEvents(ctx, owner, 0, 500)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, ev := range events {
			// 只看结局类事件（答复 / 结算 / 撤回 / 过期）；发起时的 decision.requested 不是对发起方的通知。
			if ev.DecisionID == card && ev.Kind != sessiontools.EventDecisionRequested {
				got = append(got, ev.Kind)
			}
		}
		return got
	}
	applied := issue("high")
	if _, _, err := app.finishDecision(ctx, owner, applied, decisionAnswered, relayChoiceLabel("approval.approve"), decisionByUser, "web"); err != nil {
		t.Fatal(err)
	}
	if got := kinds(applied); !slices.Equal(got, []string{sessiontools.EventDecisionAnswered, sessiontools.EventDecisionSettled}) {
		t.Fatalf("approved card events = %v", got)
	}
	withdrawn := issue("low")
	if _, err := app.agentToolCall(ctx, caller, sessiontools.WithdrawDecision, json.RawMessage(`{"decisionId":"`+withdrawn+`"}`)); err != nil {
		t.Fatal(err)
	}
	if got := kinds(withdrawn); len(got) != 0 {
		t.Fatalf("self-withdrawn card recorded events: %v", got)
	}
}

// 成员提醒的派发主路：主持一轮正在跑时，成员停下等派发者 → 提醒并入当前这一轮写进终端（交给它自己排队），
// 不再等主持这一轮结束、也不另开一轮；写不进去时只结这条提醒，主持那一轮不被写成结束（用户 11-06）。
func TestMemberNoticeWhileHostTurnRunningJoinsCurrentTurn(t *testing.T) {
	for _, tc := range []struct {
		name string
		tool string
	}{
		{name: "waiting"},
		{name: "permission_request", tool: "approval"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := newTestApp()
			dc, gen := runningTurn(t, app, "s-host", "claude-code")
			dc.memberEventsCap = true
			app.sessions.NoteDispatch("s-mem", sessionDispatch{BySession: "s-host"})
			seedTUISession(t, app, "M1", "s-mem", "codex")
			mem, ok := app.sessions.Get("s-mem")
			if !ok || mem.DispatchedBySession != "s-host" {
				t.Fatalf("前置：成员应由主持派出，得 %+v", mem)
			}
			ctx := context.Background()
			app.memberQueue.mu.Lock()
			app.memberQueue.last["s-host"] = time.Now()
			app.memberQueue.mu.Unlock()
			if tc.tool == "" {
				if err := app.storeLoopEventContext(ctx, "alice", sessiontools.EventSessionWaiting, &mem, "", "", nil, ""); err != nil {
					t.Fatal(err)
				}
			} else {
				frame, err := wire.NewFrame(wire.TypeSessionBlocked, wire.SessionBlocked{SessionID: "s-mem", Blocked: true, Tool: tc.tool, Source: "vendor-hook"})
				if err != nil {
					t.Fatal(err)
				}
				app.handleDaemonFrame("M1", frame)
				events, err := app.agentEvents.ListAgentEvents(ctx, "alice", 0, 100)
				if err != nil {
					t.Fatal(err)
				}
				var reason any
				for _, event := range events {
					if event.SessionID == "s-mem" && event.Kind == sessiontools.EventSessionWaiting {
						reason = eventDetail(event)["reason"]
					}
				}
				if reason != "approval" {
					t.Fatalf("session.waiting reason = %v, want approval", reason)
				}
			}
			if err := app.dispatchMemberNotices(ctx); err != nil {
				t.Fatal(err)
			}
			var notices []wire.MemberNotice
			for _, f := range collectDaemonFrames(dc) {
				var n wire.MemberNotice
				if f.Type == wire.TypeMemberNotice && f.Decode(&n) == nil {
					notices = append(notices, n)
				}
			}
			if len(notices) != 1 || !notices[0].Join || notices[0].Generation != gen || notices[0].SessionID != "s-host" {
				t.Fatalf("主持忙时提醒应带当前一轮代际并入写下去，got %+v", notices)
			}
			if s, _ := app.sessions.Get("s-host"); s.PhaseGeneration != gen {
				t.Fatalf("提醒不该另开一轮：gen %q → %q", gen, s.PhaseGeneration)
			}
			app.noteMemberNoticeReceipt("M1", wire.MemberNoticeReceipt{SessionID: "s-host", NoticeID: notices[0].NoticeID, Generation: gen, Status: "failed"})
			if s, _ := app.sessions.Get("s-host"); s.Phase != wire.PhaseTurnRunning || s.PhaseGeneration != gen {
				t.Fatalf("提醒写失败把主持这一轮写成了 phase=%q gen=%q", s.Phase, s.PhaseGeneration)
			}
		})
	}
}

// 网页给 Codex 发 /plan：斜杠命令不会在原生记录里变成一轮用户输入，写进去、回显对上就算送到；
// 后面那条消息不能停在「等前一条」—— 时它等的正是这条永远配对不上的 /plan。
func TestSlashCommandDoesNotBlockNextMessage(t *testing.T) {
	app := newTestApp()
	dc := seedOwnedMachine(app, "alice", "M1", "")
	dc.termDeliverCommandCap = true
	seedTUISession(t, app, "M1", "s-codex", "codex")
	ctx := context.Background()

	plan, err := app.queueSessionDelivery(ctx, "alice", "s-codex", "c1", "/plan", "web", nil, deliveryOpts{WhenBusy: "queue"})
	if err != nil {
		t.Fatal(err)
	}
	frames := termDelivers(dc)
	if len(frames) != 1 || frames[0].Kind != wire.DeliverKindCommand || frames[0].Generation != "" {
		t.Fatalf("/plan 应按命令直接写、不开轮，got %+v", frames)
	}
	app.noteSessionDelivered("M1", wire.TermDelivered{SessionID: "s-codex", DeliveryID: daemonDeliveryID(plan), Outcome: wire.DeliverDelivered, Via: "command"}) // daemon 按命令写入时就这样回报
	if got, _ := app.deliveries.lookup(ctx, "alice", "s-codex", "c1"); got.Outcome != wire.DeliverDelivered {
		t.Fatalf("/plan 回显确认后应结案为已送到，got %s/%s", got.Outcome, got.Reason)
	}

	next, err := app.queueSessionDelivery(ctx, "alice", "s-codex", "m2", "按这个计划开始做", "web", nil, deliveryOpts{WhenBusy: "queue"})
	if err != nil {
		t.Fatal(err)
	}
	if frames := termDelivers(dc); len(frames) != 1 || frames[0].DeliveryID != daemonDeliveryID(next) {
		t.Fatalf("/plan 之后的消息应当场下发，got %+v", frames)
	}
	if got, _ := app.deliveries.lookup(ctx, "alice", "s-codex", "m2"); got.Reason == wire.WaitPrevious {
		t.Fatalf("/plan 之后的消息卡在等前一条：blockedBy=%q", got.BlockedBy)
	}
}

// 已写入的消息丢了配对回执（relay 重启 / 断线），它那一轮结束且过了配对窗口后要结成「没确认」，不能永远挡住后面的消息。
func TestLostPairingOfEndedTurnDoesNotBlockNextMessage(t *testing.T) {
	app := newTestApp()
	ctx := context.Background()
	dc, gen := runningTurn(t, app, "s-claude", "claude-code")
	lookup := func(id string) sessionDelivery {
		t.Helper()
		got, err := app.deliveries.lookup(ctx, "alice", "s-claude", id)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	// d0 进了 Claude 自己的排队：补报要记下来，由排队上限兜底，不归配对扫描。
	d0, _ := sendAndReady(t, app, dc, "s-claude", "d0", "interject")
	queued := wire.TermDelivered{SessionID: d0.SessionID, DeliveryID: daemonDeliveryID(d0), Generation: gen, Outcome: wire.DeliverWritten}
	app.noteSessionDelivered("M1", queued)
	queued.Reason = "native_queued"
	app.noteSessionDelivered("M1", queued)
	if got := lookup("d0"); got.Reason != "native_queued" {
		t.Fatalf("原生排队补报丢失：%+v", got)
	}
	d1, frames := sendAndReady(t, app, dc, "s-claude", "d1", "interject")
	if len(frames) != 1 || frames[0].Generation != gen {
		t.Fatalf("立即发送应并入当前轮：%+v", frames)
	}
	lost := wire.TermDelivered{SessionID: d1.SessionID, DeliveryID: daemonDeliveryID(d1), Generation: gen, Outcome: wire.DeliverWritten}
	app.noteSessionDelivered("M1", lost)
	done := wire.TurnDone{SessionID: d1.SessionID, Generation: gen, Code: "completed"}
	app.sessions.Append(d1.SessionID, mustFrame(t, wire.TypeTurnDone, done))
	if err := app.phaseTurnDone(done); err != nil {
		t.Fatal(err)
	}
	if ready, err := app.saLostDeliveryPairsReady(ctx); err != nil || ready {
		t.Fatalf("配对窗口内定时作业不该有活：ready=%v err=%v", ready, err)
	}
	app.settleLostDeliveryPairs(ctx)
	if got := lookup("d1"); got.Outcome != wire.DeliverWritten {
		t.Fatalf("配对窗口内不应结案：%+v", got)
	}
	app.deliveries.now = func() time.Time { return time.Now().Add(wire.DeliverPairTimeout + time.Second) }
	if ready, err := app.saLostDeliveryPairsReady(ctx); err != nil || !ready {
		t.Fatalf("过窗后定时作业应选出丢了回执的那条：ready=%v err=%v", ready, err)
	}
	app.settleLostDeliveryPairs(ctx)
	if got := lookup("d1"); got.Outcome != wire.DeliverNotConfirmed || got.Reason != deliveryReasonPairLost {
		t.Fatalf("过窗后应结为没确认：%+v", got)
	}
	if got := lookup("d0"); got.Outcome != wire.DeliverWritten || got.Reason != "native_queued" {
		t.Fatalf("原生排队的那条不归配对扫描：%+v", got)
	}
	if ready, _ := app.saLostDeliveryPairsReady(ctx); ready {
		t.Fatal("结案后定时作业不该再有活")
	}
	queued.Outcome, queued.Reason = wire.DeliverDelivered, ""
	app.noteSessionDelivered("M1", queued)
	d2, frames := sendAndReady(t, app, dc, "s-claude", "d2", "queue")
	if len(frames) != 1 || frames[0].DeliveryID != daemonDeliveryID(d2) {
		t.Fatalf("后续消息应送出：%+v", frames)
	}
	if got := lookup("d2"); got.Reason == wire.WaitPrevious {
		t.Fatalf("后续消息卡在等前一条：%+v", got)
	}
	lost.Outcome = wire.DeliverDelivered
	app.noteSessionDelivered("M1", lost)
	if got := lookup("d1"); got.Outcome != wire.DeliverDelivered {
		t.Fatalf("迟到的回执应补为已送达：%+v", got)
	}
}

// 送达的每种结局都要落成终态，网页才能如实显示；没送到的留着原文以便重发。
// 会话空闲 → 入送达 → daemon 回 ready → relay 开轮带代际写下去 → daemon 回最终结果。
func TestDeliveryEndsInTerminalStateForEveryDaemonResult(t *testing.T) {
	cases := []struct {
		name, outcome, reason  string
		wantState, wantOutcome string
		turnStillRunning       bool
		notSubmitted           bool
	}{
		{"记录里出现了这条", wire.DeliverDelivered, "", "done", wire.DeliverDelivered, true, false},
		{"写进去但没等到记录确认", wire.DeliverNotConfirmed, "", "done", wire.DeliverNotConfirmed, true, false},
		{"没按回车就没确认", wire.DeliverNotConfirmed, "image_not_confirmed", "done", wire.DeliverNotConfirmed, false, true},
		{"写失败", wire.DeliverFailed, "paste_failed", "failed", wire.DeliverFailed, false, false},
		{"同一会话内部消息写失败", wire.DeliverFailed, "submit_not_taken", "failed", wire.DeliverFailed, false, false},
	}
	for _, durable := range []bool{false, true} {
		for _, tc := range cases {
			name := tc.name
			if durable {
				name = "mysql/" + name
			}
			t.Run(name, func(t *testing.T) {
				app := newTestApp()
				dc := seedOwnedMachine(app, "alice", "M1", "")
				seedTUISession(t, app, "M1", "s1", "claude-code")
				if durable {
					pg, err := OpenMySQL(context.Background(), mysqlDSN(t), zap.NewNop())
					if err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { pg.Close() })
					repo := NewMysqlSessionRepo(pg)
					session, _ := app.sessions.Get("s1")
					if err := repo.SaveSession(session); err != nil {
						t.Fatal(err)
					}
					app.sessions.repo, app.deliveries = repo, newSessionDeliveryStore(pg.db)
					t.Cleanup(func() {
						_, _ = pg.db.Exec("DELETE FROM session_deliveries WHERE session_id=?", session.ID)
						_ = repo.DeleteSession(session.ID)
					})
				}
				ctx := context.Background()
				source, opts := "web", deliveryOpts{WhenBusy: "queue"}
				if tc.reason == "submit_not_taken" {
					opts.Origin = &wire.DeliveryOrigin{Kind: wire.OriginSession, SessionID: "host"}
					seedTUISession(t, app, "M1", "host", "claude-code")
					for _, sid := range []string{"s1", "host"} {
						if _, err := app.sessions.SetTask(sid, "same-action", "member"); err != nil {
							t.Fatal(err)
						}
					}
					source = "mcp"
				}
				d, err := app.queueSessionDelivery(ctx, "alice", "s1", "d1", "看一下这个报错", source, nil, opts)
				if err != nil {
					t.Fatal(err)
				}
				termDelivers(dc)
				app.noteSessionDelivered("M1", wire.TermDelivered{SessionID: "s1", DeliveryID: daemonDeliveryID(d), Outcome: wire.DeliverReady})
				frames := termDelivers(dc)
				if len(frames) != 1 || frames[0].Generation == "" {
					t.Fatalf("空闲时 ready 之后应开轮带代际写下去，got %+v", frames)
				}
				gen := frames[0].Generation
				app.noteSessionDelivered("M1", wire.TermDelivered{SessionID: "s1", DeliveryID: daemonDeliveryID(d), Generation: gen, Outcome: tc.outcome, Reason: tc.reason, NotSubmitted: tc.notSubmitted})
				got, err := app.deliveries.lookup(ctx, "alice", "s1", "d1")
				if err != nil || got.State != tc.wantState || got.Outcome != tc.wantOutcome || got.Reason != tc.reason {
					t.Fatalf("结局应为 %s/%s/%s，got %s/%s/%s err=%v", tc.wantState, tc.wantOutcome, tc.reason, got.State, got.Outcome, got.Reason, err)
				}
				// 交出的时刻落库后读回（直接发：与受理时刻是同一刻）。
				if got.SentAt == nil || !got.SentAt.Equal(got.CreatedAt) {
					t.Fatalf("sentAt 应读回且等于 createdAt，got sentAt=%v createdAt=%v", got.SentAt, got.CreatedAt)
				}
				// 未确认与失败都留原文供恢复。
				if keep := tc.wantState == "failed" || tc.outcome == wire.DeliverNotConfirmed; keep != (got.Text == "看一下这个报错") {
					t.Fatalf("原文保留应为 %v，got %q", keep, got.Text)
				}
				s, _ := app.sessions.Get("s1")
				if running := s.Phase == wire.PhaseTurnRunning && s.PhaseGeneration == gen; running != tc.turnStillRunning {
					t.Fatalf("这条开的那一轮：phase=%q gen=%q，期望仍在跑=%v", s.Phase, s.PhaseGeneration, tc.turnStillRunning)
				}
				if tc.reason == "submit_not_taken" || tc.notSubmitted {
					events, err := app.sessions.repo.LoadEvents("s1", 0, 100)
					n, done := 0, wire.TurnDone{}
					for _, e := range events {
						if e.Type == wire.TypeTurnDone && e.Frame.Decode(&done) == nil {
							n++
						}
					}
					if err != nil || n != 1 || s.Phase != wire.PhaseReady || done.Code != map[bool]string{true: turnInputUnconfirmedCode, false: turnInputNotDeliveredCode}[tc.notSubmitted] {
						t.Fatalf("phase=%s count=%d done=%+v err=%v", s.Phase, n, done, err)
					}
				}
				if tc.outcome == wire.DeliverNotConfirmed {
					if err := app.deliveries.discard(ctx, "alice", "s1", "d1"); err != nil {
						t.Fatalf("discard unconfirmed: %v", err)
					}
					// A second unconfirmed row exercises the real replaces admission path.
					copy := got
					copy.DeliveryID = "unconfirmed-copy"
					if _, err := app.deliveries.create(ctx, copy); err != nil {
						t.Fatal(err)
					}
					if err := app.deliveries.update(ctx, copy); err != nil {
						t.Fatal(err)
					}
					if _, err := app.queueSessionDelivery(ctx, "alice", "s1", "d2", "看一下这个报错", "web", nil, deliveryOpts{Replaces: copy.DeliveryID}); err != nil {
						t.Fatalf("replace unconfirmed: %v", err)
					}
					old, err := app.deliveries.lookup(ctx, "alice", "s1", copy.DeliveryID)
					if err != nil || old.State != deliveryStateReplaced || old.Text != "" {
						t.Fatalf("old=%+v err=%v", old, err)
					}
				}
			})
		}

	}
	t.Run("旧 daemon 的空代际送达回执：这一轮不是这条开的也结案，后面不被压（Q1）", func(t *testing.T) {
		ctx := context.Background()
		app := newTestApp()
		dc, _ := runningTurn(t, app, "s1", "claude-code")
		d, _ := sendAndReady(t, app, dc, "s1", "d1", "interject")
		app.noteSessionDelivered("M1", wire.TermDelivered{SessionID: "s1", DeliveryID: daemonDeliveryID(d), Outcome: wire.DeliverDelivered})
		if got, err := app.deliveries.lookup(ctx, "alice", "s1", "d1"); err != nil || got.State != "done" || got.Outcome != wire.DeliverDelivered {
			t.Errorf("空代际送达回执应结案：%s/%s err=%v", got.State, got.Outcome, err)
		}
		next, err := app.queueSessionDelivery(ctx, "alice", "s1", "d2", "再说一句", "web", nil, deliveryOpts{WhenBusy: "interject"})
		if err != nil {
			t.Fatal(err)
		}
		if frames := termDelivers(dc); len(frames) != 1 || frames[0].DeliveryID != daemonDeliveryID(next) || frames[0].Generation != "" {
			t.Fatalf("后面的消息应立即握手：%+v", frames)
		}
		if got, err := app.deliveries.lookup(ctx, "alice", "s1", "d2"); err != nil || got.Reason == wire.WaitPrevious {
			t.Fatalf("后面的消息不应等待队首：reason=%q err=%v", got.Reason, err)
		}
	})
	t.Run("一直没写进去就超时", func(t *testing.T) {
		app := newTestApp()
		dc := seedOwnedMachine(app, "alice", "M1", "")
		seedTUISession(t, app, "M1", "s1", "claude-code")
		ctx := context.Background()
		now := app.deliveries.timeNow()
		app.deliveries.now = func() time.Time { return now }
		d, err := app.queueSessionDelivery(ctx, "alice", "s1", "d1", "看一下这个报错", "web", nil, deliveryOpts{WhenBusy: "queue"})
		if err != nil {
			t.Fatal(err)
		}
		termDelivers(dc)
		now = now.Add(sessionDeliveryReplayWindow)
		app.noteSessionDelivered("M1", wire.TermDelivered{SessionID: "s1", DeliveryID: daemonDeliveryID(d), Outcome: wire.DeliverReady})
		got, err := app.deliveries.lookup(ctx, "alice", "s1", "d1")
		if err != nil || got.State != "failed" || got.Reason != wire.DeliverReasonTimeout || got.Text != "看一下这个报错" {
			t.Fatalf("超时应落失败终态并保留原文，got %s/%s/%s %q err=%v", got.State, got.Outcome, got.Reason, got.Text, err)
		}
		for _, f := range termDelivers(dc) {
			if f.Generation != "" {
				t.Fatalf("超时的那条不能再写进终端：%+v", f)
			}
		}
	})
	t.Run("代际不同的写入回执仍不采信", func(t *testing.T) {
		ctx := context.Background()
		app := newTestApp()
		dc, gen := runningTurn(t, app, "s1", "claude-code")
		d, _ := sendAndReady(t, app, dc, "s1", "d1", "interject")
		res := wire.TermDelivered{SessionID: "s1", DeliveryID: daemonDeliveryID(d), Generation: "other-gen", Outcome: wire.DeliverWritten}
		app.noteSessionDelivered("M1", res)
		if got, err := app.deliveries.lookup(ctx, "alice", "s1", "d1"); err != nil || got.State != "inflight" || got.Generation != gen {
			t.Fatalf("代际不同的写入回执应被丢弃：%s/%s generation=%q err=%v", got.State, got.Outcome, got.Generation, err)
		}
		res.Outcome = wire.DeliverDelivered
		app.noteSessionDelivered("M1", res)
		if got, err := app.deliveries.lookup(ctx, "alice", "s1", "d1"); err != nil || got.State != "done" || got.Outcome != wire.DeliverDelivered || got.Generation != res.Generation {
			t.Fatalf("代际不同的送达回执应结案：%s/%s generation=%q err=%v", got.State, got.Outcome, got.Generation, err)
		}
	})
}

func joinedDeliveryForReceipt(t *testing.T, app *App) (*wsConn, sessionDelivery) {
	t.Helper()
	dc, gen := runningTurn(t, app, "s1", "claude-code")
	d, frames := sendAndReady(t, app, dc, "s1", "d1", "interject")
	if len(frames) != 1 || frames[0].DeliveryID != daemonDeliveryID(d) || frames[0].Generation != gen || !frames[0].Join {
		t.Fatalf("夹具应并入当前轮 %q：%+v", gen, frames)
	}
	got, err := app.deliveries.lookup(context.Background(), "alice", "s1", "d1")
	if err != nil || got.State != "inflight" || got.Generation != gen {
		t.Fatalf("夹具应保存当前轮代际：state=%s generation=%q err=%v", got.State, got.Generation, err)
	}
	return dc, got
}

func TestDeliveredReceiptSettlesWhateverGeneration(t *testing.T) {
	ctx := context.Background()
	t.Run("旧尝试的代际", func(t *testing.T) {
		app := newTestApp()
		dc := seedOwnedMachine(app, "alice", "M1", "")
		seedTUISession(t, app, "M1", "s1", "claude-code")
		d, frames := sendAndReady(t, app, dc, "s1", "d1", "queue")
		if len(frames) != 1 || frames[0].Generation == "" {
			t.Fatalf("这条消息应开新一轮：%+v", frames)
		}
		gen := frames[0].Generation
		if openedBy, open := app.sessions.TurnOpenedBy("s1", gen); !open || openedBy != daemonDeliveryID(d) {
			t.Fatalf("新轮应由这条消息打开：openedBy=%q open=%v", openedBy, open)
		}
		before, err := app.sessions.repo.LoadEvents("s1", 0, 100)
		if err != nil || len(before) == 0 {
			t.Fatalf("应已有会话历史：%v", err)
		}
		res := wire.TermDelivered{SessionID: "s1", DeliveryID: daemonDeliveryID(d), Generation: "old-gen", Outcome: wire.DeliverDelivered}
		app.noteSessionDelivered("M1", res)
		got, err := app.deliveries.lookup(ctx, "alice", "s1", "d1")
		if err != nil || got.State != "done" || got.Outcome != wire.DeliverDelivered || got.Generation != res.Generation {
			t.Fatalf("旧代际的送达回执应结案并保存回执代际：%s/%s generation=%q err=%v", got.State, got.Outcome, got.Generation, err)
		}
		if _, open := app.sessions.TurnOpenedBy("s1", gen); open {
			t.Errorf("这条消息开的轮 %q 应已撤销", gen)
		}
		events, err := app.sessions.repo.LoadEvents("s1", before[len(before)-1].Seq, 100)
		if err != nil {
			t.Fatal(err)
		}
		var done []wire.TurnDone
		for _, event := range events {
			if event.Type == wire.TypeTurnDone {
				var frame wire.TurnDone
				if err := event.Frame.Decode(&frame); err != nil {
					t.Fatal(err)
				}
				done = append(done, frame)
			}
		}
		if len(done) != 1 || done[0].Generation != gen || done[0].Code != "relay_input_already_delivered" || done[0].Message != "这条消息已经送到，无需重发" {
			t.Fatalf("历史应恰好多出一条带结束码和文案的撤轮帧：%+v", done)
		}
	})

	t.Run("撤回卡住的队首", func(t *testing.T) {
		app := newTestApp()
		dc, d := joinedDeliveryForReceipt(t, app)
		withdrawCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		type withdrawResult struct {
			value any
			err   error
		}
		result := make(chan withdrawResult, 1)
		go func() {
			value, err := app.withdrawSessionDelivery(withdrawCtx, "alice", "s1", "d1")
			result <- withdrawResult{value, err}
		}()
		select {
		case msg := <-dc.send:
			var frame wire.TermDeliveryCancel
			if msg.json.Type != wire.TypeTermDeliveryCancel || msg.json.Decode(&frame) != nil || frame.DeliveryID != daemonDeliveryID(d) {
				t.Fatalf("应向 daemon 撤回队首：%+v", msg.json)
			}
		case out := <-result:
			t.Fatalf("撤回在询问 daemon 前返回：%+v err=%v", out.value, out.err)
		case <-withdrawCtx.Done():
			t.Fatal("未收到撤回帧")
		}
		app.noteSessionDelivered("M1", wire.TermDelivered{SessionID: "s1", DeliveryID: daemonDeliveryID(d), Outcome: wire.DeliverDelivered})
		out := <-result
		status, _ := out.value.(map[string]any)
		if out.err != nil || status["status"] != "already_final" {
			t.Errorf("撤回应返回 already_final：%+v err=%v", out.value, out.err)
		}
		if got, err := app.deliveries.lookup(ctx, "alice", "s1", "d1"); err != nil || got.State != "done" || got.Outcome != wire.DeliverDelivered {
			t.Fatalf("撤回后应保存已送达：%s/%s/%s err=%v", got.State, got.Outcome, got.Reason, err)
		}
	})

	t.Run("到期中", func(t *testing.T) {
		app := newTestApp()
		now := app.deliveries.timeNow()
		app.deliveries.now = func() time.Time { return now }
		_, d := joinedDeliveryForReceipt(t, app)
		now = d.CreatedAt.Add(sessionDeliveryReplayWindow)
		app.retrySessionDeliveryPage(ctx, "")
		got, err := app.deliveries.lookup(ctx, "alice", "s1", "d1")
		if err != nil || got.State != "inflight" || got.Reason != deliveryReasonExpiring || got.Generation != d.Generation {
			t.Fatalf("带代际的行应进入到期流程：%s/%s generation=%q err=%v", got.State, got.Reason, got.Generation, err)
		}
		app.noteSessionDelivered("M1", wire.TermDelivered{SessionID: "s1", DeliveryID: daemonDeliveryID(d), Outcome: wire.DeliverDelivered})
		if got, err := app.deliveries.lookup(ctx, "alice", "s1", "d1"); err != nil || got.State != "done" || got.Outcome != wire.DeliverDelivered || got.Generation != d.Generation {
			t.Fatalf("到期中的行应采信空代际送达回执：%s/%s/%s generation=%q err=%v", got.State, got.Outcome, got.Reason, got.Generation, err)
		}
	})

	t.Run("暂定超时后复活", func(t *testing.T) {
		app := newTestApp()
		now := app.deliveries.timeNow()
		app.deliveries.now = func() time.Time { return now }
		_, d := joinedDeliveryForReceipt(t, app)
		now = d.CreatedAt.Add(sessionDeliveryReplayWindow)
		app.retrySessionDeliveryPage(ctx, "")
		got, err := app.deliveries.lookup(ctx, "alice", "s1", "d1")
		if err != nil || got.State != "inflight" || got.Reason != deliveryReasonExpiring {
			t.Fatalf("夹具应正在等待到期撤回的回执：%s/%s err=%v", got.State, got.Reason, err)
		}
		now = got.UpdatedAt.Add(expiringGrace + time.Second)
		app.retrySessionDeliveryPage(ctx, "")
		got, err = app.deliveries.lookup(ctx, "alice", "s1", "d1")
		if err != nil || got.State != "failed" || got.Reason != deliveryReasonProvisional || got.Generation != d.Generation {
			t.Fatalf("宽限期过后应落暂定超时：%s/%s generation=%q err=%v", got.State, got.Reason, got.Generation, err)
		}
		app.noteSessionDelivered("M1", wire.TermDelivered{SessionID: "s1", DeliveryID: daemonDeliveryID(d), Outcome: wire.DeliverDelivered})
		if got, err := app.deliveries.lookup(ctx, "alice", "s1", "d1"); err != nil || got.State != "done" || got.Outcome != wire.DeliverDelivered || got.Generation != d.Generation {
			t.Fatalf("迟到的空代际送达回执应复活暂定超时的行：%s/%s/%s generation=%q err=%v", got.State, got.Outcome, got.Reason, got.Generation, err)
		}
	})

	t.Run("重投自愈", func(t *testing.T) {
		app := newTestApp()
		now := app.deliveries.timeNow()
		app.deliveries.now = func() time.Time { return now }
		dc, d := joinedDeliveryForReceipt(t, app)
		next, err := app.queueSessionDelivery(ctx, "alice", "s1", "d2", "再说一句", "web", nil, deliveryOpts{WhenBusy: "interject"})
		if err != nil {
			t.Fatal(err)
		}
		if frames := termDelivers(dc); len(frames) != 0 {
			t.Fatalf("队首未结案，后面的消息应继续等待：%+v", frames)
		}
		now = now.Add(11 * time.Second)
		app.retrySessionDeliveryPage(ctx, "")
		if frames := termDelivers(dc); len(frames) != 1 || frames[0].DeliveryID != daemonDeliveryID(d) || frames[0].Generation != d.Generation {
			t.Fatalf("第一拍应只重发带当前轮代际的队首：%+v", frames)
		}
		app.noteSessionDelivered("M1", wire.TermDelivered{SessionID: "s1", DeliveryID: daemonDeliveryID(d), Outcome: wire.DeliverDelivered})
		if got, err := app.deliveries.lookup(ctx, "alice", "s1", "d1"); err != nil || got.State != "done" || got.Outcome != wire.DeliverDelivered {
			t.Errorf("重投收到送达回执后队首应结案：%s/%s err=%v", got.State, got.Outcome, err)
		}
		now = now.Add(11 * time.Second)
		app.retrySessionDeliveryPage(ctx, "")
		if frames := termDelivers(dc); len(frames) != 1 || frames[0].DeliveryID != daemonDeliveryID(next) || frames[0].Generation != "" {
			t.Fatalf("第二拍应让后面的消息握手：%+v", frames)
		}
	})

	t.Run("ACP 会话", func(t *testing.T) {
		app := newTestApp()
		dc := seedOwnedMachine(app, "alice", "M1", "")
		dc.termDeliverJoinCap = true
		app.registry.ApplyReportedAgents("M1", []AgentInfo{{Name: "deepseek", Vendor: "deepseek-harness", Installed: true,
			Caps: &wire.AgentCaps{ACP: true, SendNowMode: "turn_end"}}}, MachineScope{})
		if err := app.sessions.Start(wire.SessionStarted{SessionID: "s1", MachineID: "M1", Agent: "deepseek", Vendor: "deepseek-harness", Transport: wire.SessionTransportACP, StartedBy: "alice"}); err != nil {
			t.Fatal(err)
		}
		boundary, started := app.prepareTurnStarted("s1")
		if !started {
			t.Fatal("ACP 会话应能开轮")
		}
		d, frames := sendAndReady(t, app, dc, "s1", "d1", "interject")
		if len(frames) != 1 || frames[0].Generation != boundary.Generation || !frames[0].Join {
			t.Fatalf("夹具应并入 ACP 当前轮：%+v", frames)
		}
		app.noteSessionDelivered("M1", wire.TermDelivered{SessionID: "s1", DeliveryID: daemonDeliveryID(d), Outcome: wire.DeliverDelivered})
		if got, err := app.deliveries.lookup(ctx, "alice", "s1", "d1"); err != nil || got.State != "inflight" || got.Generation != boundary.Generation {
			t.Fatalf("ACP 送达仍应核对代际：state=%s generation=%q err=%v", got.State, got.Generation, err)
		}
	})
}

// 排在一条正在等的消息后面（第一条停在「等你先回答」）：第二条如实说在等前一条，并广播出去（C6）。
func TestMessageBehindWaitingHeadSaysWaitingPrevious(t *testing.T) {
	app := newTestApp()
	dc := seedOwnedMachine(app, "alice", "M1", "")
	dc.termDeliverJoinCap, dc.termDeliverNativeQueueCap = true, true
	seedTUISession(t, app, "M1", "s1", "claude-code")
	ctx := context.Background()
	first, err := app.queueSessionDelivery(ctx, "alice", "s1", "d1", "先问一句", "web", nil, deliveryOpts{})
	if err != nil {
		t.Fatal(err)
	}
	app.noteSessionDelivered("M1", wire.TermDelivered{SessionID: "s1", DeliveryID: daemonDeliveryID(first), Outcome: wire.DeliverWaiting, Reason: wire.WaitAnswer})
	if got, _ := app.deliveries.lookup(ctx, "alice", "s1", "d1"); got.Reason != wire.WaitAnswer {
		t.Fatalf("夹具：第一条应停在等你先回答，got %s/%s", got.Outcome, got.Reason)
	}
	if _, err := app.queueSessionDelivery(ctx, "alice", "s1", "d2", "再说一句", "web", nil, deliveryOpts{}); err != nil {
		t.Fatal(err)
	}
	got, err := app.deliveries.lookup(ctx, "alice", "s1", "d2")
	if err != nil || got.Outcome != wire.DeliverWaiting || got.Reason != wire.WaitPrevious || got.BlockedBy != "d1" {
		t.Fatalf("第二条应如实在等前一条：%s/%s blockedBy=%q err=%v", got.Outcome, got.Reason, got.BlockedBy, err)
	}
	for _, f := range termDelivers(dc) {
		if f.DeliveryID == daemonDeliveryID(got) {
			t.Fatalf("前一条还在等，第二条不该下发：%+v", f)
		}
	}
}

func codexSubmissionReturns(t *testing.T) (*App, *wsConn, string, func(string) sessionDelivery) {
	t.Helper()
	a := newTestApp()
	task := seedCodenameTask(t, a, "交审退回")
	dc := seedOwnedMachine(a, "userA", "m1", "")
	dc.termDeliverJoinCap, dc.termDeliverNativeQueueCap = true, true
	mustStartLegacySessionFixture(a.sessions, wire.SessionStarted{
		SessionID: "sMember", MachineID: "m1", Agent: "codex", Vendor: "codex", Workspace: "~/work", TUI: true, StartedBy: "userA",
	})
	boundary, ok := a.prepareTurnStarted("sMember")
	if !ok {
		t.Fatal("成员未开轮")
	}
	return a, dc, boundary.Generation, func(id string) sessionDelivery {
		t.Helper()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		body, _ := json.Marshal(actionSubmission{TargetSession: "sMember", SourceSession: "sMember", LaneKey: "J", Kind: "report", State: "submitted", Audience: "host", ReviewMode: "host_first"})
		row, err := a.dossier.WriteActionRecord(ctx, ActionRecordWrite{
			Record: ActionWorkRecord{Owner: "userA", TaskID: task, Kind: "submission", ID: id, Data: body},
			Idem:   &WriteKeyClaim{Key: "seed-" + id, Op: "submission", ArgsSHA: digest.JSON(string(body))},
			Now:    time.Now(),
		})
		if err != nil {
			t.Fatal(err)
		}
		args, _ := json.Marshal(decideSubmissionArgs{dossierTarget: dossierTarget{ActionID: task}, SubmissionID: id, ExpectedVersion: row.Version, Decision: "must_fix", Note: "补齐证据", IdempotencyKey: id})
		result := make(chan error, 1)
		go func() {
			_, err := a.decideSubmission(ctx, localSessionAgent("userA", "sLead"), args)
			result <- err
		}()
		frame := groupAwaitFrame(t, dc, wire.TypeTermDeliver)
		cancel()
		if err := <-result; err != nil {
			t.Fatal(err)
		}
		d, err := a.deliveries.lookup(context.Background(), "userA", "sMember", "submission-return:"+id+":2")
		var cmd wire.TermDeliver
		if err != nil || frame.Decode(&cmd) != nil || cmd.DeliveryID != daemonDeliveryID(d) ||
			cmd.Generation != boundary.Generation || !cmd.Join || cmd.NativeQueue {
			t.Fatalf("退回应借用当前轮代际：%+v，err=%v", cmd, err)
		}
		return d
	}
}

// C2
func TestSubmissionReturnRehandshakesAtTurnEnd(t *testing.T) {
	for _, tc := range []struct {
		name      string
		doneFirst bool
	}{
		{"turn_done_before_receipt", true},
		{"receipt_before_turn_done", false},
		{"receipt_lost", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, dc, gen, returnSubmission := codexSubmissionReturns(t)
			d := returnSubmission("sb_return")
			id := daemonDeliveryID(d)
			done := mustFrame(t, wire.TypeTurnDone, wire.TurnDone{SessionID: d.SessionID, Generation: gen, Code: "completed"})
			if tc.name == "receipt_lost" {
				// 退回的 waiting_turn 回执丢了：轮末重发不能再带借来的旧代际。
				a.handleDaemonFrame("m1", done)
				ctx := context.Background()
				row, err := a.deliveries.lookup(ctx, "userA", d.SessionID, d.DeliveryID)
				s, _ := a.sessions.Get(d.SessionID)
				if err != nil || row.Generation != gen || s.Phase != wire.PhaseReady {
					t.Fatalf("前提：行上仍带借来的代际、会话已回到 ready：%+v phase=%q err=%v", row, s.Phase, err)
				}
				if _, err := a.dispatchSessionDelivery(ctx, row, s); err != nil {
					t.Fatal(err)
				}
				if frames := termDelivers(dc); len(frames) != 1 || frames[0].DeliveryID != id || frames[0].Generation != "" || frames[0].Join {
					t.Fatalf("重发应清掉已作废的借用代际、以握手发出：%+v", frames)
				}
				if row, err = a.deliveries.lookup(ctx, "userA", d.SessionID, d.DeliveryID); err != nil || row.Generation != "" {
					t.Fatalf("清掉的代际应已落库：%+v err=%v", row, err)
				}
				return
			}
			wait := wire.TermDelivered{SessionID: d.SessionID, DeliveryID: id, Generation: gen, Outcome: "waiting", Reason: "waiting_turn", Via: "appserver"}
			if tc.doneFirst {
				a.handleDaemonFrame("m1", done)
			} else {
				a.noteSessionDelivered("m1", wait)
			}
			if frames := termDelivers(dc); len(frames) != 0 {
				t.Fatalf("只收到一个事件时不应重新握手：%+v", frames)
			}
			if tc.doneFirst {
				a.noteSessionDelivered("m1", wait)
			} else {
				a.handleDaemonFrame("m1", done)
			}
			if frames := termDelivers(dc); len(frames) != 1 || frames[0].DeliveryID != id || frames[0].Generation != "" || frames[0].Join {
				t.Fatalf("两个事件齐了应立即以同编号重新握手：%+v", frames)
			}
		})
	}
}

// C3
func TestSubmissionReturnsUnblockFollowingHostMessage(t *testing.T) {
	a, dc, gen, returnSubmission := codexSubmissionReturns(t)
	ctx := context.Background()
	const sid = "sMember"
	waitTurn := func(d sessionDelivery) {
		a.noteSessionDelivered("m1", wire.TermDelivered{SessionID: sid, DeliveryID: daemonDeliveryID(d), Generation: gen, Outcome: "waiting", Reason: "waiting_turn", Via: "appserver"})
	}
	first := returnSubmission("sb_first")
	waitTurn(first)
	second := returnSubmission("sb_second")
	if second.State != "inflight" || second.Outcome != "" {
		t.Fatalf("第二条退回应已受理、尚无回执：%+v", second)
	}
	raw := json.RawMessage(`{"sessionId":"sMember","deliveryId":"host-msg","idempotencyKey":"host-msg","text":"请按顺序处理","whenBusy":"queue"}`)
	out, err := a.sessionToolWrite(withSessionToolAgent(ctx, localSessionAgent("userA", "sLead")), "userA", sessiontools.Send, raw)
	message, ok := out.(sessionDeliveryReceipt)
	if err != nil || !ok || message.Reason != "waiting_previous" || message.BlockedBy != first.DeliveryID {
		t.Fatalf("主持消息应在等第一条退回：%+v，err=%v", out, err)
	}
	waitTurn(second)
	turn := gen
	for _, d := range []sessionDelivery{first, second, message.sessionDelivery} {
		id := daemonDeliveryID(d)
		a.handleDaemonFrame("m1", mustFrame(t, wire.TypeTurnDone, wire.TurnDone{SessionID: sid, Generation: turn, Code: "completed"}))
		if frames := termDelivers(dc); len(frames) != 1 || frames[0].DeliveryID != id || frames[0].Generation != "" || frames[0].Join {
			t.Fatalf("应按顺序握手 %s：%+v", d.DeliveryID, frames)
		}
		receipt := wire.TermDelivered{SessionID: sid, DeliveryID: id, Outcome: "ready", Via: "appserver"}
		a.noteSessionDelivered("m1", receipt)
		writes := termDelivers(dc)
		if len(writes) != 1 || writes[0].DeliveryID != id || writes[0].Generation == "" || writes[0].Generation == turn || writes[0].Join {
			t.Fatalf("%s 应带新代际写出恰好一次：%+v", d.DeliveryID, writes)
		}
		turn = writes[0].Generation
		receipt.Outcome, receipt.Generation = "delivered", turn
		a.noteSessionDelivered("m1", receipt)
		got, err := a.deliveries.lookup(ctx, "userA", sid, d.DeliveryID)
		if err != nil || got.Outcome != "delivered" || got.BlockedBy != "" {
			t.Fatalf("%s 应完成送达并清掉阻塞编号：%+v，err=%v", d.DeliveryID, got, err)
		}
	}
	a.handleDaemonFrame("m1", mustFrame(t, wire.TypeTurnDone, wire.TurnDone{SessionID: sid, Generation: turn, Code: "completed"}))
	if frames := termDelivers(dc); len(frames) != 0 {
		t.Fatalf("送达后不应重发：%+v", frames)
	}
	s, _ := a.sessions.Get(sid)
	view := a.sessionToolViewOf(s, a.sessionPendingIndexFor("userA"))
	if view.PendingDeliveryCount == nil || *view.PendingDeliveryCount != 0 {
		t.Fatalf("应没有待送消息，视图：%+v", view)
	}
}

func newSendNowRelay(t *testing.T, mode string) (*App, *wsConn, Session, string) {
	t.Helper()
	a := newTestApp()
	dc := seedOwnedMachine(a, "alice", "M1", "")
	dc.termDeliverJoinCap, dc.termDeliverNativeQueueCap = true, true
	vendor := "antigravity"
	if mode == "turn_end" {
		vendor = "deepseek-harness"
	}
	a.registry.ApplyReportedAgents("M1", []AgentInfo{{Name: vendor, Vendor: vendor, Installed: true,
		Caps: &wire.AgentCaps{ACP: true, SendNowMode: mode}}}, MachineScope{})
	mustStartLegacySessionFixture(a.sessions, wire.SessionStarted{SessionID: "send-now", MachineID: "M1", Agent: vendor,
		Vendor: vendor, Workspace: "/w", StartedBy: "alice", TUI: true, Transport: wire.SessionTransportACP})
	started, ok := a.prepareTurnStarted("send-now")
	if !ok {
		t.Fatal("cannot open the relay turn")
	}
	s, _ := a.sessions.Get("send-now")
	termDelivers(dc)
	return a, dc, s, started.Generation
}

func TestACPSendNowRelayPath(t *testing.T) {
	ctx := context.Background()
	for _, name := range []string{"insert_now", "replay", "drop_borrowed_generation", "queue", "held_head", "rejected"} {
		t.Run(name, func(t *testing.T) {
			a, dc, s, gen := newSendNowRelay(t, "join")
			var d sessionDelivery
			var frames []wire.TermDeliver
			switch name {
			case "insert_now":
				stage, err := a.stagedDo(ctx, s.ID, stagedq.Op{Kind: stagedq.OpStage, Message: stagedq.Message{
					ID: "B", Text: "插一句", Owner: "alice", Source: "web", At: a.staged.nowMs()}}, nil)
				if err != nil || !stage.OK {
					t.Fatalf("stage: %+v, %v", stage, err)
				}
				rev := stage.List.Rev
				result, err := a.stagedDo(ctx, s.ID, stagedq.Op{Kind: stagedq.OpInsertNow, ID: "B", Rev: &rev}, nil)
				if err != nil || !result.OK {
					t.Fatalf("insert_now: %+v, %v", result, err)
				}
				d, err = a.deliveries.lookup(ctx, "alice", s.ID, "B")
				if err != nil {
					t.Fatal(err)
				}
				termDelivers(dc)
				a.noteSessionDelivered("M1", wire.TermDelivered{SessionID: s.ID, DeliveryID: daemonDeliveryID(d), Outcome: "ready"})
				frames = termDelivers(dc)
			case "queue":
				var err error
				d, err = a.queueSessionDelivery(ctx, "alice", s.ID, "B", "普通排队", "mcp", nil, deliveryOpts{WhenBusy: "queue"})
				if err != nil {
					t.Fatal(err)
				}
				termDelivers(dc)
				a.noteSessionDelivered("M1", wire.TermDelivered{SessionID: s.ID, DeliveryID: daemonDeliveryID(d), Outcome: "ready"})
				for _, frame := range termDelivers(dc) {
					if frame.Join || frame.Generation != "" {
						t.Fatalf("queue joined running turn: %+v", frame)
					}
				}
				return
			case "rejected":
				var err error
				d, err = a.queueSessionDelivery(ctx, "alice", s.ID, "B", "可重发原文", "web", nil, deliveryOpts{WhenBusy: "interject",
					Attachments: []wire.DeliverAttachment{{Name: "notice.txt", Path: "/w/.kite-uploads/acp-fixture/notice.txt", Mime: "text/plain", Size: 32}}})
				if err != nil {
					t.Fatal(err)
				}
				termDelivers(dc)
				a.noteSessionDelivered("M1", wire.TermDelivered{SessionID: s.ID, DeliveryID: daemonDeliveryID(d), Outcome: "ready"})
				frames = termDelivers(dc)
			default:
				d, frames = sendAndReady(t, a, dc, s.ID, "B", "interject")
			}
			if len(frames) != 1 || !frames[0].Join || frames[0].Generation != gen {
				t.Fatalf("expected borrowed Join, got %+v", frames)
			}
			reply := func(outcome, reason, generation, via string) {
				a.noteSessionDelivered("M1", wire.TermDelivered{SessionID: s.ID, DeliveryID: daemonDeliveryID(d), Outcome: outcome,
					Reason: reason, Generation: generation, Via: via})
			}
			lookup := func() sessionDelivery {
				got, err := a.deliveries.lookup(ctx, "alice", s.ID, d.DeliveryID)
				if err != nil {
					t.Fatal(err)
				}
				return got
			}
			switch name {
			case "replay":
				a.sendSessionDelivery(ctx, lookup())
				if frames := termDelivers(dc); len(frames) != 1 || !frames[0].Join || frames[0].Generation != gen {
					t.Fatalf("replay lost borrowed Join: %+v", frames)
				}
			case "drop_borrowed_generation":
				reply("waiting", "waiting_turn", gen, "")
				reply("waiting", "waiting_turn", "", "")
				if got := lookup(); got.Generation != "" {
					t.Fatalf("borrowed generation survived: %+v", got)
				}
				a.sendSessionDelivery(ctx, lookup())
				reply("ready", "", "", "")
				if frames := termDelivers(dc); len(frames) != 0 {
					t.Fatalf("retries borrowed another generation before the boundary: %+v", frames)
				}
				if err := a.phaseTurnDone(wire.TurnDone{SessionID: s.ID, Generation: gen, Code: "completed"}); err != nil {
					t.Fatal(err)
				}
				deadline := time.After(2 * time.Second)
			handshake:
				for {
					select {
					case packet := <-dc.send:
						var next wire.TermDeliver
						if packet.json.Type == wire.TypeTermDeliver && packet.json.Decode(&next) == nil && next.DeliveryID == daemonDeliveryID(d) {
							if next.Generation != "" || next.Join {
								t.Fatalf("first frame after the boundary still borrows the old turn: %+v", next)
							}
							break handshake
						}
					case <-deadline:
						t.Fatal("ending the turn did not trigger a new handshake")
					}
				}
				reply("ready", "", "", "")
				if frames := termDelivers(dc); !slices.ContainsFunc(frames, func(frame wire.TermDeliver) bool {
					return frame.DeliveryID == daemonDeliveryID(d) && !frame.Join && frame.Generation != "" && frame.Generation != gen
				}) {
					t.Fatalf("ready after turn end did not get a fresh generation: %+v", frames)
				}
			case "held_head":
				reply("waiting", "waiting_answer", gen, "")
				_, frames := sendAndReady(t, a, dc, s.ID, "C", "interject")
				if len(frames) != 1 || !frames[0].Join || frames[0].Generation != gen {
					t.Fatalf("held head blocked C: %+v", frames)
				}
			case "rejected":
				for range 2 {
					reply("failed", "not_sent", gen, "acp_join_rejected")
				}
				got := lookup()
				list, err := a.staged.snapshot(ctx, s.ID)
				if err != nil || len(list.Items) != 1 || list.Items[0].Text != "可重发原文" || len(list.Items[0].Attachments) != 1 || got.Reason != "not_sent" || got.Via != "acp_join_rejected" || got.Text != "可重发原文" {
					t.Fatalf("rejected delivery=%+v staged=%+v err=%v", got, list, err)
				}
				if current, _ := a.sessions.Get(s.ID); current.PhaseGeneration != gen || current.Phase != wire.PhaseTurnRunning {
					t.Fatal("rejected prompt closed borrowed turn")
				}
			}
		})
	}
}

// F-MCP-J5：旧 daemon 把云鸢工具没接上报成「设置没生效」时，relay 记成工具连接状态（不进 UnappliedDetails），成员提醒照发。
// F-MCP-J6：成员的工具之后接上了，再给主持发一条「已就绪」；状态不变不重发。
func TestMemberToolConnectionNotices(t *testing.T) {
	var gate atomic.Pointer[chan struct{}]
	app := NewAppWithDeps(&Config{}, zap.NewNop(), AppDeps{AgentEvents: gatedEventLog{AgentEventLog: newMemAgentEventLog(), gate: &gate}})
	app.updateRunRepo = newMemoryMachineUpdateRunRepo()
	seedOwnedMachine(app, "userA", "m1", "")
	mustStartLegacySessionFixture(app.sessions, wire.SessionStarted{SessionID: "sMember", MachineID: "m1", Agent: "claude", Vendor: "claude-code", TUI: true, StartedBy: "userA", ActionRole: wire.ActionRoleWorker})
	notices := func() map[string]int {
		all, _ := app.agentEvents.ListAgentEvents(context.Background(), "userA", 0, 200)
		out := map[string]int{}
		for _, ev := range all {
			out[fmt.Sprint(ev.Kind, eventDetail(ev)["reason"])]++
		}
		return out
	}
	// 写提醒卡住时帧入口照常返回：提醒在后台排队，不占着读帧。
	held := make(chan struct{})
	gate.Store(&held)
	handled := make(chan struct{})
	go func() {
		app.handleDaemonFrame("m1", mustFrame(t, wire.TypeSessionUnapplied, wire.SessionUnapplied{SessionID: "sMember", UnappliedOptions: []string{"kite_tools"}, UnappliedDetails: []wire.UnappliedDetail{{Code: "kite_tools", Reason: "not_ready_first_turn"}}}))
		close(handled)
	}()
	select {
	case <-handled:
	case <-time.After(time.Second):
		t.Fatal("member tool notice blocked the daemon frame")
	}
	close(held)
	session, _ := app.sessions.Get("sMember")
	notReady, ready := sessiontools.EventSessionNotice+"tools_not_ready", sessiontools.EventSessionNotice+"tools_ready"
	if session.ToolsAttached == nil || *session.ToolsAttached || len(session.UnappliedDetails)+len(session.UnappliedOptions) != 0 {
		t.Fatalf("legacy tool report: toolsAttached=%v unapplied=%v/%v", session.ToolsAttached, session.UnappliedOptions, session.UnappliedDetails)
	}
	waitFor(t, func() bool { got := notices(); return got[notReady] == 1 && got[ready] == 0 }, "legacy tool report did not notify once")
	attached := true
	attachedFrame := mustFrame(t, wire.TypeSessionMCPState, wire.SessionMCPState{SessionID: "sMember", ToolsAttached: &attached})
	app.handleDaemonFrame("m1", attachedFrame)
	if current, _ := app.sessions.Get("sMember"); current.ToolsAttached == nil || !*current.ToolsAttached {
		t.Fatalf("late tools/list did not update the relay session: toolsAttached=%v", current.ToolsAttached)
	}
	app.handleDaemonFrame("m1", attachedFrame)
	waitFor(t, func() bool { got := notices(); return got[notReady] == 1 && got[ready] == 1 }, "notices after the tools attached")

	// 旧 daemon 报的其它原因（启动参数被拒等）同样转成工具连接状态，提醒用「这次接不上」的说法。
	mustStartLegacySessionFixture(app.sessions, wire.SessionStarted{SessionID: "sRefused", MachineID: "m1", Agent: "claude", Vendor: "claude-code", TUI: true, StartedBy: "userA", ActionRole: wire.ActionRoleWorker})
	app.handleDaemonFrame("m1", mustFrame(t, wire.TypeSessionUnapplied, wire.SessionUnapplied{SessionID: "sRefused", UnappliedOptions: []string{"kite_tools"}, UnappliedDetails: []wire.UnappliedDetail{{Code: "kite_tools", Reason: "managed_refused"}}}))
	refused, _ := app.sessions.Get("sRefused")
	if refused.ToolsAttached == nil || *refused.ToolsAttached || len(refused.UnappliedDetails)+len(refused.UnappliedOptions) != 0 {
		t.Fatalf("legacy refused tools: toolsAttached=%v unapplied=%v/%v", refused.ToolsAttached, refused.UnappliedOptions, refused.UnappliedDetails)
	}
	waitFor(t, func() bool { return notices()[sessiontools.EventSessionNotice+"tools_unavailable"] == 1 }, "refused tools did not notify as unavailable")
	all, _ := app.agentEvents.ListAgentEvents(context.Background(), "userA", 0, 200)
	for _, ev := range all {
		if text := fmt.Sprint(eventDetail(ev)["text"]); eventDetail(ev)["reason"] == "tools_unavailable" &&
			(text != agenttext.T(agenttext.ZH, "action.member.tools_unavailable", nil) || strings.Contains(text, "MCP")) {
			t.Fatalf("unavailable notice text: %q", text)
		}
	}
}

// gatedEventLog 在 gate 设了通道时，让事件写入等到通道关闭（或请求到期）。
type gatedEventLog struct {
	AgentEventLog
	gate *atomic.Pointer[chan struct{}]
}

func (g gatedEventLog) AppendAgentEvent(ctx context.Context, ev AgentEvent, dedupe string) (AgentEvent, bool, error) {
	if held := g.gate.Load(); held != nil {
		select {
		case <-*held:
		case <-ctx.Done():
			return AgentEvent{}, false, ctx.Err()
		}
	}
	return g.AgentEventLog.AppendAgentEvent(ctx, ev, dedupe)
}
