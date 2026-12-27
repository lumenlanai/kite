package relay

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/internal/stagedq"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

// 忙时暂存的核心流程，全程走生产入口：网页经 /v1/sessions/:id/staged 改列表，daemon 经 turn.done 报这一轮结束。
// 忙不忙只看会话阶段（I1）：用例从不发 conv.turn，排队条照样按阶段进、按阶段的一轮结束出。
// 一轮在跑 → 暂存两条 → 合并 → 编辑合并后的那条 → 再暂存一条并立即发送 → 这一轮结束送队首一条 → 下一轮结束再送一条。
type stagedCoreEnv struct {
	t   *testing.T
	app *App
	r   *gin.Engine
	dc  *wsConn
	sid string
	rev uint64
	gen string // 当前这一轮的代际（relay 签发）
}

const stagedCoreUser = "u1" // 网页凭据；relay 认出的账号是 user-u1

func newStagedCoreEnv(t *testing.T) *stagedCoreEnv {
	t.Helper()
	app := NewApp(&Config{}, zap.NewNop())
	app.updateRunRepo = newMemoryMachineUpdateRunRepo()
	useTestWebAuthn(app, stubWebAuthn{})
	r := gin.New()
	app.RegisterRoutes(r)
	dc := seedOwnedMachine(app, "user-"+stagedCoreUser, "M1", "")
	// 生产 daemon 握手时声明的能力：并入当前轮、交给 Claude 原生排队、撤回排队。
	dc.termDeliverJoinCap, dc.termDeliverNativeQueueCap = true, true
	dc.termQueueWithdrawCap = true
	seedTUISession(t, app, "M1", "s1", "claude-code")
	e := &stagedCoreEnv{t: t, app: app, r: r, dc: dc, sid: "s1"}
	e.turnStarts()
	return e
}

// turnStarts 开新一轮：relay 签发代际，会话阶段进入在跑。
func (e *stagedCoreEnv) turnStarts() {
	e.t.Helper()
	b, ok := e.app.prepareTurnStarted(e.sid)
	if !ok {
		e.t.Fatal("开不了新一轮")
	}
	e.gen = b.Generation
}

// turnDone 以 daemon 的身份报这一轮结束（与生产同一条入口：dispatchCurrentDaemonMessage → turn.done）。
func (e *stagedCoreEnv) turnDone(code string) {
	e.t.Helper()
	raw, err := json.Marshal(mustFrame(e.t, wire.TypeTurnDone, wire.TurnDone{SessionID: e.sid, Generation: e.gen, Code: code}))
	if err != nil {
		e.t.Fatal(err)
	}
	e.app.dispatchCurrentDaemonMessage("M1", e.dc, websocket.TextMessage, raw)
	if s, _ := e.app.sessions.Get(e.sid); s.Phase == wire.PhaseTurnRunning {
		e.t.Fatalf("daemon 报了这一轮结束（%s），会话阶段仍在跑", code)
	}
}

// force 在网页上点终端排队里那条消息的「强制送达」。
func (e *stagedCoreEnv) force(key string) (int, string) {
	e.t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/sessions/"+e.sid+"/queue/force", strings.NewReader(`{"idempotencyKey":"`+key+`"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+stagedCoreUser)
	w := httptest.NewRecorder()
	e.r.ServeHTTP(w, req)
	return w.Code, w.Body.String()
}

// call 发一个网页请求，回状态码与正文；正文里有列表就记下最新版本。
func (e *stagedCoreEnv) call(method, path string, body any) (int, map[string]json.RawMessage) {
	e.t.Helper()
	var rd *strings.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = strings.NewReader(string(b))
	} else {
		rd = strings.NewReader("")
	}
	req := httptest.NewRequest(method, "/v1/sessions/"+e.sid+"/staged"+path, rd)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+stagedCoreUser)
	w := httptest.NewRecorder()
	e.r.ServeHTTP(w, req)
	var out map[string]json.RawMessage
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	if raw, ok := out["list"]; ok {
		var l wire.StagedList
		if json.Unmarshal(raw, &l) == nil {
			e.rev = l.Rev
		}
	}
	return w.Code, out
}

func (e *stagedCoreEnv) list() wire.StagedList {
	e.t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/v1/sessions/"+e.sid+"/staged", nil)
	req.Header.Set("Authorization", "Bearer "+stagedCoreUser)
	w := httptest.NewRecorder()
	e.r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		e.t.Fatalf("读列表 %d %s", w.Code, w.Body.String())
	}
	var l wire.StagedList
	if err := json.Unmarshal(w.Body.Bytes(), &l); err != nil {
		e.t.Fatal(err)
	}
	e.rev = l.Rev
	return l
}

func (e *stagedCoreEnv) ids() []string {
	var ids []string
	for _, it := range e.list().Items {
		ids = append(ids, it.ID)
	}
	return ids
}

// delivery 等某条消息进送达记录（暂存出队是同步交给送达入口的，这里留宽限只为不靠时序碰运气）。
func (e *stagedCoreEnv) delivery(id string) (sessionDelivery, bool) {
	e.t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		if d, err := e.app.deliveries.lookup(context.Background(), "user-"+stagedCoreUser, e.sid, id); err == nil {
			return d, true
		}
		if time.Now().After(deadline) {
			return sessionDelivery{}, false
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (e *stagedCoreEnv) noDelivery(id string) {
	e.t.Helper()
	if d, err := e.app.deliveries.lookup(context.Background(), "user-"+stagedCoreUser, e.sid, id); err == nil {
		e.t.Fatalf("%s 不该已经送出：%+v", id, d)
	}
}

func TestStagedListCorePath(t *testing.T) {
	t.Run("merged_failure_cancels_its_own_turn", func(t *testing.T) {
		e := newStagedCoreEnv(t)
		for _, m := range []struct{ id, text string }{{"a", "第一段"}, {"b", "第二段"}} {
			if code, _ := e.call(http.MethodPost, "", map[string]any{"id": m.id, "text": m.text}); code != http.StatusAccepted {
				t.Fatalf("stage %s: %d", m.id, code)
			}
		}
		if code, _ := e.call(http.MethodPost, "/merge", map[string]any{"ids": []string{"a", "b"}, "newId": "merged", "rev": e.rev}); code != http.StatusOK {
			t.Fatalf("merge: %d", code)
		}
		mergedText := e.list().Items[0].Text
		e.turnDone("completed")
		d, ok := e.delivery("merged")
		if !ok {
			t.Fatal("merged delivery missing")
		}
		e.daemonSays(wire.TermDelivered{DeliveryID: daemonDeliveryID(d), Outcome: wire.DeliverReady})
		gen := e.awaitGeneration(daemonDeliveryID(d))
		started, found, err := e.app.sessions.repo.LoadEventByGeneration(e.sid, wire.TypeTurnStarted, gen)
		var event wire.TurnStarted
		if err != nil || !found || started.Frame.Decode(&event) != nil || event.OpenedBy != daemonDeliveryID(d) {
			t.Fatalf("openedBy: %+v found=%v err=%v", event, found, err)
		}
		e.daemonSays(wire.TermDelivered{DeliveryID: daemonDeliveryID(d), Generation: gen, Outcome: wire.DeliverFailed, Reason: wire.DeliverReasonSubmitNotTaken, Erased: true})
		failed := e.waitDelivery("merged", "failed merged delivery", func(d sessionDelivery) bool { return d.State == "failed" })
		if failed.Text != mergedText {
			t.Fatalf("failed text changed: %+v", failed)
		}
		_, done, err := e.app.sessions.TurnDoneByGeneration(e.sid, gen)
		if err != nil || !done {
			t.Fatalf("opening delivery did not cancel its turn: done=%v err=%v", done, err)
		}
	})
	for _, tc := range []struct {
		name, agent, vendor, reported, observed, want string
		acp, joined, caps, legacyJoin, nilHub         bool
	}{
		{"process_wins", "antigravity", "antigravity", "join", "none", "none", true, true, true, false, false},
		{"acp_without_join", "antigravity", "antigravity", "join", "", "none", true, false, true, false, false},
		{"acp_nil_hub", "antigravity", "antigravity", "join", "join", "none", true, true, true, false, true},
		{"old_acp_caps", "antigravity", "antigravity", "", "", "none", true, true, true, true, false},
		{"old_acp_no_caps", "antigravity", "antigravity", "", "", "none", true, true, false, false, false},
		{"old_pty_caps", "claude-code", "claude-code", "", "", "terminal_queue", false, true, true, true, false},
		{"old_pty_no_caps", "claude-code", "claude-code", "", "", "terminal_queue", false, true, false, false, false},
		{"kimi", "", "kimi", "", "", "none", false, true, true, false, false},
		{"vendor_fallback", "", "codex", "join", "", "join", false, true, true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := newTestApp()
			dc := seedOwnedMachine(app, "alice", "M1", "")
			dc.termDeliverJoinCap = tc.joined
			info := AgentInfo{Vendor: tc.vendor, Name: tc.vendor, Installed: true}
			if tc.caps {
				info.Caps = &wire.AgentCaps{SendNowMode: tc.reported, JoinRunningTurn: tc.legacyJoin, ACP: tc.acp}
			}
			app.registry.ApplyReportedAgents("M1", []AgentInfo{info}, MachineScope{})
			event := wire.SessionStarted{SessionID: "cap", MachineID: "M1", Agent: tc.agent, Vendor: tc.vendor, Workspace: "/w", TUI: true, StartedBy: "alice"}
			if tc.acp {
				event.Transport = wire.SessionTransportACP
			}
			mustStartLegacySessionFixture(app.sessions, event)
			if _, ok := app.prepareTurnStarted("cap"); !ok {
				t.Fatal("session not running")
			}
			if tc.observed != "" {
				_, err := app.sessions.SetRuntimeOptions("cap", wire.RuntimeOptions{Source: wire.RuntimeSourceSendNow, At: time.Now(), SendNowMode: tc.observed})
				if err != nil {
					t.Fatal(err)
				}
			}
			if tc.nilHub {
				app.hub = nil
			}
			view := app.stagedView("cap", stagedq.Empty())
			if !view.Busy || view.SendNowMode != tc.want || view.SendNow != (tc.want != "none") {
				t.Fatalf("wrong staged capability: %+v", view)
			}
		})
	}
	t.Run("capability_change_repushes_same_revision", func(t *testing.T) {
		app, dc, s, _ := newSendNowRelay(t, "join")
		out, err := app.stagedDo(context.Background(), s.ID, stagedq.Op{Kind: stagedq.OpStage, Message: stagedq.Message{
			ID: "q", Text: "暂存消息", At: app.staged.nowMs(), Owner: "alice", Source: "web"}}, nil)
		if err != nil || !out.OK {
			t.Fatalf("stage: %+v %v", out, err)
		}
		web := fakeDaemonConn()
		web.actor = "alice"
		app.hub.addWeb(web)
		update := mustFrame(t, wire.TypeSessionRuntimeOptions, wire.SessionRuntimeOptions{SessionID: s.ID, Options: wire.RuntimeOptions{
			Source: wire.RuntimeSourceSendNow, At: time.Now(), SendNowMode: wire.SendNowNone}})
		raw, err := json.Marshal(update)
		if err != nil {
			t.Fatal(err)
		}
		app.dispatchCurrentDaemonMessage("M1", dc, websocket.TextMessage, raw)
		for _, frame := range collectDaemonFrames(web) {
			var list wire.StagedList
			if frame.Type == wire.TypeSessionStaged && frame.Decode(&list) == nil && list.Rev == out.List.Rev && !list.SendNow && list.SendNowMode == "none" {
				return
			}
		}
		t.Fatal("capability change did not repush the busy list")
	})
	t.Run("in_turn_pair", func(t *testing.T) {
		app, dc, s, _ := newSendNowRelay(t, "turn_end")
		out, err := app.stagedDo(context.Background(), s.ID, stagedq.Op{Kind: stagedq.OpStage, Message: stagedq.Message{
			ID: "q", Text: "暂存消息", At: app.staged.nowMs(), Owner: "alice", Source: "web"}}, nil)
		if err != nil || !out.OK {
			t.Fatalf("stage: %+v %v", out, err)
		}
		web := fakeDaemonConn()
		web.actor = "alice"
		app.hub.addWeb(web)
		pushed := func(inTurn bool, until string) {
			t.Helper()
			current, _ := app.sessions.Get(s.ID)
			if view := app.stagedView(s.ID, stagedq.Empty()); view.SendNowMode != "turn_end" || view.SendNowInTurn != inTurn || app.nativeQueuedUntil(current) != until {
				t.Fatalf("view=%+v until=%s", view, app.nativeQueuedUntil(current))
			}
		}
		report := func(inTurn bool) {
			t.Helper()
			raw, err := json.Marshal(mustFrame(t, wire.TypeSessionRuntimeOptions, wire.SessionRuntimeOptions{SessionID: s.ID, Options: wire.RuntimeOptions{
				Source: wire.RuntimeSourceSendNow, At: time.Now(), SendNowMode: wire.SendNowTurnEnd, SendNowInTurn: inTurn}}))
			if err != nil {
				t.Fatal(err)
			}
			collectDaemonFrames(web)
			app.dispatchCurrentDaemonMessage("M1", dc, websocket.TextMessage, raw)
			for _, frame := range collectDaemonFrames(web) {
				var list wire.StagedList
				if frame.Type == wire.TypeSessionStaged && frame.Decode(&list) == nil && list.SendNowInTurn == inTurn {
					return
				}
			}
			t.Fatalf("sendNowInTurn=%v alone did not repush the busy list", inTurn)
		}
		report(true)
		pushed(true, "tool")
		// A later snapshot without a mode keeps the pair.
		if _, err := app.sessions.SetRuntimeOptions(s.ID, wire.RuntimeOptions{Source: wire.RuntimeSourceObserved, At: time.Now(), Model: "deepseek-flash"}); err != nil {
			t.Fatal(err)
		}
		pushed(true, "tool")
		// An older runtime reports the mode alone: the flag goes with it.
		report(false)
		pushed(false, "turn_end")
		// Reattach follows the same rule.
		reattach := func(mode string) {
			t.Helper()
			if err := app.sessions.Start(wire.SessionStarted{SessionID: s.ID, MachineID: "M1", Agent: s.Agent, Vendor: s.Vendor, Workspace: "/w",
				StartedBy: "alice", TUI: true, Transport: wire.SessionTransportACP,
				RuntimeOptions: &wire.RuntimeOptions{Source: wire.RuntimeSourceStartup, At: time.Now(), SendNowMode: mode}}); err != nil {
				t.Fatal(err)
			}
		}
		report(true)
		reattach("")
		pushed(true, "tool")
		reattach(wire.SendNowTurnEnd)
		pushed(false, "turn_end")
	})
	e := newStagedCoreEnv(t)

	// 一轮在跑：两条都进列表，不送。
	for _, m := range []struct{ id, text string }{{"m1", "先看测试"}, {"m2", "再看文档"}} {
		before := e.rev
		code, out := e.call(http.MethodPost, "", map[string]any{"id": m.id, "text": m.text})
		if code != http.StatusAccepted || string(out["result"]) != `"staged"` {
			t.Fatalf("忙时 %s 应进暂存，got %d %v", m.id, code, out)
		}
		if e.rev <= before {
			t.Fatalf("暂存一条后版本没涨：%d → %d", before, e.rev)
		}
		e.noDelivery(m.id)
	}
	if got := e.ids(); strings.Join(got, ",") != "m1,m2" {
		t.Fatalf("列表顺序 %v", got)
	}

	// 拿旧版本改：拒，列表不动。
	stale := e.rev - 1
	if code, out := e.call(http.MethodPost, "/merge", map[string]any{"ids": []string{"m1", "m2"}, "newId": "m3", "rev": stale}); code != http.StatusConflict || string(out["error"]) != strconv.Quote(wire.StagedStale) {
		t.Fatalf("旧版本合并应 409 stale，got %d %v", code, out)
	}

	// 合并：两条变一条新的，正文两段都在。
	if code, out := e.call(http.MethodPost, "/merge", map[string]any{"ids": []string{"m1", "m2"}, "newId": "m3", "rev": e.rev}); code != http.StatusOK {
		t.Fatalf("合并 %d %v", code, out)
	}
	l := e.list()
	if len(l.Items) != 1 || l.Items[0].ID != "m3" || !strings.Contains(l.Items[0].Text, "先看测试") || !strings.Contains(l.Items[0].Text, "再看文档") {
		t.Fatalf("合并后的列表 %+v", l.Items)
	}

	// 编辑合并后的那条并保存。
	if code, out := e.call(http.MethodPost, "/m3/edit", map[string]any{"rev": e.rev}); code != http.StatusOK {
		t.Fatalf("进入编辑 %d %v", code, out)
	}
	if code, out := e.call(http.MethodPut, "/m3", map[string]any{"rev": e.rev, "text": "先看测试，再看文档，最后跑一遍"}); code != http.StatusOK {
		t.Fatalf("保存编辑 %d %v", code, out)
	}

	// 再暂存两条，其中 m4 立即发送：按插话写进当前这一轮，不等结束。
	for _, id := range []string{"m4", "m5"} {
		if code, out := e.call(http.MethodPost, "", map[string]any{"id": id, "text": "补一句 " + id}); code != http.StatusAccepted {
			t.Fatalf("暂存 %s %d %v", id, code, out)
		}
	}
	if code, out := e.call(http.MethodPost, "/m4/send", map[string]any{"rev": e.rev}); code != http.StatusOK || string(out["sent"]) != `"m4"` {
		t.Fatalf("立即发送 %d %v", code, out)
	}
	if d, ok := e.delivery("m4"); !ok || d.WhenBusy != "interject" || d.State == "failed" {
		t.Fatalf("立即发送的那条：%+v ok=%v", d, ok)
	}
	if got := e.ids(); strings.Join(got, ",") != "m3,m5" {
		t.Fatalf("立即发送后列表 %v", got)
	}
	e.noDelivery("m3")
	// daemon 像生产一样回执插话：先 ready，relay 沿用这一轮的代际重发并入，记录里随后出现了这一条。
	m4, _ := e.delivery("m4")
	e.daemonSays(wire.TermDelivered{DeliveryID: daemonDeliveryID(m4), Outcome: wire.DeliverReady})
	gen := e.awaitGeneration(daemonDeliveryID(m4))
	e.daemonSays(wire.TermDelivered{DeliveryID: daemonDeliveryID(m4), Generation: gen, Outcome: wire.DeliverDelivered})
	e.waitDelivery("m4", "插话应配对成已送达", func(d sessionDelivery) bool { return d.Outcome == wire.DeliverDelivered })

	// 这一轮结束：只送队首一条，正文是编辑后的；由这一个结束事件触发、恰好下发一次（C2，没有轮询重发）。
	termDelivers(e.dc)
	e.turnDone("completed")
	d, ok := e.delivery("m3")
	if !ok || d.Text != "先看测试，再看文档，最后跑一遍" || d.State == "failed" {
		t.Fatalf("一轮结束后队首应按编辑后的正文送出：%+v ok=%v", d, ok)
	}
	if n := e.awaitTermDelivers(daemonDeliveryID(d)); n != 1 {
		t.Fatalf("一轮结束后队首应恰好下发 1 次，got %d", n)
	}
	e.noDelivery("m5")
	if got := e.ids(); strings.Join(got, ",") != "m5" {
		t.Fatalf("送出队首后列表 %v", got)
	}

	// 下一轮开始、结束：再送一条，列表清空。
	e.turnStarts()
	e.noDelivery("m5")
	e.turnDone("completed")
	if d, ok := e.delivery("m5"); !ok || d.State == "failed" {
		t.Fatalf("下一轮结束后 m5 应送出：%+v ok=%v", d, ok)
	}
	if got := e.ids(); len(got) != 0 {
		t.Fatalf("全部送完列表应空，got %v", got)
	}

	// 会话阶段空着：网页发送直接送，不进排队条；回包同样带列表，说明此刻不忙（C1）。
	code, out := e.call(http.MethodPost, "", map[string]any{"id": "m6", "text": "空着时发"})
	var l2 wire.StagedList
	if code != http.StatusAccepted || string(out["result"]) != `"sent"` || json.Unmarshal(out["list"], &l2) != nil || l2.Busy {
		t.Fatalf("空着时应直接送并回不忙的列表，got %d %v", code, out)
	}
	if d, ok := e.delivery("m6"); !ok || d.State == "failed" {
		t.Fatalf("空着时发的那条应交给送达入口：%+v ok=%v", d, ok)
	}
}

// awaitTermDelivers 等这条送达的下发帧出现（下发在送达通道里异步发生），再数一共几帧。
func (e *stagedCoreEnv) awaitTermDelivers(did string) int {
	e.t.Helper()
	n, deadline := 0, time.Now().Add(3*time.Second)
	for n == 0 && time.Now().Before(deadline) {
		n += countTermDelivers(e.dc, did)
		time.Sleep(5 * time.Millisecond)
	}
	return n + countTermDelivers(e.dc, did)
}

func countTermDelivers(dc *wsConn, did string) int {
	n := 0
	for _, f := range termDelivers(dc) {
		if f.DeliveryID == did {
			n++
		}
	}
	return n
}

// daemon 以生产入口回一次送达结果（term.delivered 帧）。
func (e *stagedCoreEnv) daemonSays(res wire.TermDelivered) {
	e.t.Helper()
	res.SessionID = e.sid
	raw, err := json.Marshal(mustFrame(e.t, wire.TypeTermDelivered, res))
	if err != nil {
		e.t.Fatal(err)
	}
	e.app.dispatchCurrentDaemonMessage("M1", e.dc, websocket.TextMessage, raw)
}

// waitDelivery 等某条送达记录满足条件（daemon 回执经接收队列异步落库）。
func (e *stagedCoreEnv) waitDelivery(id, what string, ok func(sessionDelivery) bool) sessionDelivery {
	e.t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		d, err := e.app.deliveries.lookup(context.Background(), "user-"+stagedCoreUser, e.sid, id)
		if err == nil && ok(d) {
			return d
		}
		if time.Now().After(deadline) {
			e.t.Fatalf("%s：%s，现在是 %s/%s/%s", id, what, d.State, d.Outcome, d.Reason)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// awaitGeneration 等 relay 在 ready 之后带着代际重发这条送达，回那个代际。
func (e *stagedCoreEnv) awaitGeneration(did string) string {
	e.t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		for _, f := range termDelivers(e.dc) {
			if f.DeliveryID == did && f.Generation != "" {
				return f.Generation
			}
		}
		if time.Now().After(deadline) {
			e.t.Fatalf("%s 回了 ready，relay 没有带代际重发", did)
		}
		time.Sleep(time.Millisecond)
	}
}

// intoNativeQueue 让 daemon 像生产一样回执：先 ready，relay 带上当前一轮的代际重发，再回「已写入、进了 Claude 自己的排队」。
func (e *stagedCoreEnv) intoNativeQueue(id string) {
	e.t.Helper()
	d, ok := e.delivery(id)
	if !ok {
		e.t.Fatalf("%s 没有交给送达入口", id)
	}
	did := daemonDeliveryID(d)
	e.daemonSays(wire.TermDelivered{DeliveryID: did, Outcome: wire.DeliverReady})
	gen := e.awaitGeneration(did)
	e.daemonSays(wire.TermDelivered{DeliveryID: did, Generation: gen, Outcome: wire.DeliverWritten, Reason: "native_queued"})
	e.waitDelivery(id, "应停在 Claude 自己的排队里", func(d sessionDelivery) bool {
		return d.Outcome == wire.DeliverWritten && d.Reason == "native_queued"
	})
}

// withdraw 在网页上点那条排队中消息的「撤回」，扮演 daemon 回答下发的撤回帧（恰好一帧），回 HTTP 状态与正文。
func (e *stagedCoreEnv) withdraw(id string, answer func(wire.TermQueueWithdraw) wire.TermQueueWithdrawResult) (int, string) {
	e.t.Helper()
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		req := httptest.NewRequest(http.MethodDelete, "/v1/sessions/"+e.sid+"/messages/"+id, nil)
		req.Header.Set("Authorization", "Bearer "+stagedCoreUser)
		w := httptest.NewRecorder()
		e.r.ServeHTTP(w, req)
		done <- w
	}()
	var cmds []wire.TermQueueWithdraw
	deadline := time.Now().Add(3 * time.Second)
	for len(cmds) == 0 {
		for _, f := range collectDaemonFrames(e.dc) {
			var cmd wire.TermQueueWithdraw
			if f.Type == wire.TypeTermQueueWithdraw && f.Decode(&cmd) == nil {
				cmds = append(cmds, cmd)
			}
		}
		if len(cmds) == 0 && time.Now().After(deadline) {
			e.t.Fatal("撤回排队中的消息没有下发撤回帧")
		}
		time.Sleep(time.Millisecond)
	}
	if len(cmds) != 1 || cmds[0].SessionID != e.sid {
		e.t.Fatalf("一次撤回应恰好下发一帧：%+v", cmds)
	}
	res := answer(cmds[0])
	res.SessionID, res.RequestID = e.sid, cmds[0].RequestID
	raw, err := json.Marshal(mustFrame(e.t, wire.TypeTermQueueWithdrawResult, res))
	if err != nil {
		e.t.Fatal(err)
	}
	e.app.dispatchCurrentDaemonMessage("M1", e.dc, websocket.TextMessage, raw)
	w := <-done
	for _, f := range collectDaemonFrames(e.dc) {
		if f.Type == wire.TypeTermQueueWithdraw {
			e.t.Fatal("同一次撤回下发了第二帧")
		}
	}
	return w.Code, w.Body.String()
}

func (e *stagedCoreEnv) texts() []string {
	var out []string
	for _, it := range e.list().Items {
		out = append(out, it.Text)
	}
	return out
}

// 待发送 → 立即发送 → 进 Claude 自己的排队 → 撤回 → 回到待发送（用户 2026-11-07 定的发送流程），全程走生产入口：
// 立即发送的那条写进 Claude 后停在它的排队里（等工具间隙或这一轮结束；强制送达见本用例末尾）。
// 撤回 = 排队里的全部按原先后退回待发送队首（Claude 只能整体弹回），列表停在「暂停逐条送出」，这一轮结束也不自动送；
// 改好之后再点立即发送照常送。撤回没成（终端输入框里有字）时排队与待发送都原样不动。
func TestStagedNativeQueueWithdrawCorePath(t *testing.T) {
	e := newStagedCoreEnv(t)
	for _, m := range []struct{ id, text string }{{"m1", "先看测试"}, {"m2", "再看文档"}} {
		if code, out := e.call(http.MethodPost, "", map[string]any{"id": m.id, "text": m.text}); code != http.StatusAccepted || string(out["result"]) != `"staged"` {
			t.Fatalf("忙时 %s 应进待发送，got %d %v", m.id, code, out)
		}
	}
	if code, out := e.call(http.MethodPost, "/m1/send", map[string]any{"rev": e.rev}); code != http.StatusOK || string(out["sent"]) != `"m1"` {
		t.Fatalf("立即发送 %d %v", code, out)
	}
	e.intoNativeQueue("m1")
	m1, _ := e.delivery("m1")

	// 撤回没成：终端输入框里有没发出的字。如实告诉网页，排队与待发送都不动。
	code, body := e.withdraw("m1", func(wire.TermQueueWithdraw) wire.TermQueueWithdrawResult {
		return wire.TermQueueWithdrawResult{Outcome: wire.QueueWithdrawUnavailable, Reason: wire.QueueWithdrawInputBusy}
	})
	if code != http.StatusConflict || !strings.Contains(body, `"withdraw_input_busy"`) {
		t.Fatalf("撤回没成应 409 withdraw_input_busy，got %d %s", code, body)
	}
	if d, _ := e.delivery("m1"); d.Outcome != wire.DeliverWritten || d.Reason != "native_queued" {
		t.Fatalf("撤回没成，那条仍在排队：%s/%s", d.Outcome, d.Reason)
	}
	if got := e.texts(); strings.Join(got, "|") != "再看文档" {
		t.Fatalf("撤回没成，待发送不该变：%v", got)
	}

	// 撤回：排队里的两句（立即发送的那条 + 终端里敲进排队的一句）按原先后退回待发送队首。
	code, body = e.withdraw("m1", func(wire.TermQueueWithdraw) wire.TermQueueWithdrawResult {
		return wire.TermQueueWithdrawResult{Outcome: wire.QueueWithdrawn, InputCleared: true, Items: []wire.TermQueueWithdrawItem{
			{DeliveryID: daemonDeliveryID(m1), Text: "先看测试"}, {Text: "终端里排的一句"},
		}}
	})
	if code != http.StatusOK || !strings.Contains(body, `"returnedToStaged":2`) {
		t.Fatalf("撤回应 200 并退回 2 条，got %d %s", code, body)
	}
	e.waitDelivery("m1", "撤回后应结案为已撤回", func(d sessionDelivery) bool { return d.State == "failed" && d.Reason == "withdrawn" })
	l := e.list()
	if l.Mode != wire.StagedModeHeld {
		t.Fatalf("撤回后待发送应停在暂停逐条送出，got %q", l.Mode)
	}
	if got := e.texts(); strings.Join(got, "|") != "先看测试|终端里排的一句|再看文档" {
		t.Fatalf("撤回的话应按原先后排在队首：%v", got)
	}
	back := l.Items[0].ID
	if back == "m1" {
		t.Fatal("退回的那条要换新编号：旧编号已是一条撤回了的送达，再发会被当成重复")
	}

	// 这一轮结束：暂停中，一条都不自动送。
	e.turnDone("completed")
	for _, it := range e.list().Items {
		e.noDelivery(it.ID)
	}
	if got := e.texts(); len(got) != 3 {
		t.Fatalf("暂停中这一轮结束不该出队：%v", got)
	}

	// 改好之后再点立即发送：照常送出，正文是撤回前那条。
	e.turnStarts()
	if code, body := e.force("nothing"); code != http.StatusConflict || !strings.Contains(body, `"nothing_queued"`) {
		t.Fatalf("终端排队里没有消息时强制送达应 409 nothing_queued，got %d %s", code, body)
	}
	if code, out := e.call(http.MethodPost, "/"+back+"/send", map[string]any{"rev": e.rev}); code != http.StatusOK {
		t.Fatalf("退回的那条再立即发送 %d %v", code, out)
	}
	if d, ok := e.delivery(back); !ok || d.Text != "先看测试" || d.WhenBusy != "interject" || d.State == "failed" {
		t.Fatalf("退回的那条再立即发送：%+v ok=%v", d, ok)
	}
	e.intoNativeQueue(back)
	if code, out := e.call(http.MethodPost, "/resume", map[string]any{"rev": e.rev}); code != http.StatusOK || out["sent"] != nil {
		t.Fatalf("这一轮还在跑时恢复逐条送出：不当场送，got %d %v", code, out)
	}

	// 未声明新能力的 daemon：气泡上的「强制送达」仍只写一次 Claude 的 Ctrl+X Ctrl+S。
	collectDaemonFrames(e.dc)
	claude := []AgentInfo{{Name: "claude", Vendor: "claude-code", Installed: true, Version: "2.1.274 (Claude Code)"}}
	e.app.registry.ApplyReportedAgents("M1", claude, MachineScope{})
	if code, body := e.force("old-cli"); code != http.StatusConflict || !strings.Contains(body, `"claude_send_now_upgrade_required"`) {
		t.Fatalf("旧版 Claude 应提示升级，got %d %s", code, body)
	}
	for _, f := range collectDaemonFrames(e.dc) {
		if f.Type == wire.TypeTermInput {
			t.Fatal("旧版 Claude 不应收到任何强制送达按键")
		}
	}
	e.dc.claudeForceEscCap = true
	if code, body := e.force("old-cli-with-cap"); code != http.StatusConflict || !strings.Contains(body, `"claude_send_now_upgrade_required"`) {
		t.Fatalf("daemon 声明强制送达能力时，旧版 Claude 仍应提示升级，got %d %s", code, body)
	}
	for _, f := range collectDaemonFrames(e.dc) {
		if f.Type == wire.TypeTermInput {
			t.Fatal("daemon 声明强制送达能力时，旧版 Claude 也不应收到 term.input")
		}
	}
	e.dc.claudeForceEscCap = false
	claude = []AgentInfo{{Name: "claude", Vendor: "claude-code", Installed: true, Version: "2.1.275 (Claude Code)"}}
	e.app.registry.ApplyReportedAgents("M1", claude, MachineScope{})
	if code, body := e.force("legacy"); code != http.StatusOK {
		t.Fatalf("强制送达 %d %s", code, body)
	}
	if again, err := e.app.sessionToolWrite(context.Background(), "user-"+stagedCoreUser, sessiontools.SendQueuedNow, json.RawMessage(`{"sessionId":"s1","idempotencyKey":"legacy"}`)); err != nil || again.(queueForceResult).Status != "sent" {
		t.Fatalf("MCP 用同一个键重试应拿回同一个结果：%+v err=%v", again, err)
	}
	inputs := 0
	for _, f := range collectDaemonFrames(e.dc) {
		switch f.Type {
		case wire.TypeTermInput:
			var in wire.TermInput
			if err := f.Decode(&in); err != nil {
				t.Fatal(err)
			}
			data, err := base64.StdEncoding.DecodeString(in.DataB64)
			if err != nil || string(data) != "\x18\x13" || in.Intent != wire.TermInputIntentForceQueued {
				t.Fatalf("Claude 强制送达应写 Ctrl+X Ctrl+S，实际字节 %x，intent=%q，解码错误=%v", data, in.Intent, err)
			}
			inputs++
		case wire.TypeTermQueueWithdraw, wire.TypeSessionStop:
			t.Fatalf("强制送达发出了 %s", f.Type)
		}
	}
	if inputs != 1 {
		t.Fatalf("同一个键（网页 + MCP）应恰好写 1 次组合键，got %d", inputs)
	}

	e.dc.claudeForceEscCap = true
	forced := make(chan int, 1)
	go func() {
		code, _ := e.force("k1")
		forced <- code
	}()
	select {
	case frame := <-e.dc.send:
		var in wire.TermInput
		if frame.json.Type != wire.TypeTermInput || frame.json.Decode(&in) != nil {
			t.Fatalf("强制送达应下发 term.input：%+v", frame.json)
		}
		data, err := base64.StdEncoding.DecodeString(in.DataB64)
		if err != nil || string(data) != "\x1b" || in.Intent != wire.TermInputIntentForceQueued || in.SessionID != e.sid || in.RequestID == "" {
			t.Fatalf("强制送达应下发带请求编号的 ESC：%+v，字节 %x，解码错误 %v", in, data, err)
		}
		e.app.noteWebTermInputResult("M1", wire.TermInputResult{SessionID: e.sid, RequestID: in.RequestID, Result: "written"})
	case <-time.After(2 * time.Second):
		t.Fatal("强制送达没有下发 ESC")
	}
	select {
	case code := <-forced:
		if code != http.StatusOK {
			t.Fatalf("daemon 确认已写后应回 200，got %d", code)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("强制送达没有接受 daemon 回执")
	}
	if s, _ := e.app.sessions.Get(e.sid); s.Phase != wire.PhaseTurnRunning || s.PhaseGeneration != e.gen {
		t.Fatalf("relay 没收到 daemon 的轮次事件，阶段不该动：phase=%s gen=%s", s.Phase, s.PhaseGeneration)
	}
	if d, _ := e.delivery(back); d.Outcome != wire.DeliverWritten || d.Reason != "native_queued" {
		t.Fatalf("强制送达不撤回：那条应仍在终端排队里，got %s/%s", d.Outcome, d.Reason)
	}
	e.turnDone("cancelled")
	if l := e.list(); l.Mode != wire.StagedModeAuto {
		t.Fatalf("强制送达打断这一轮后，排队条应保持逐条送出，got %s", l.Mode)
	}
	e.turnStarts()
	d, _ := e.delivery(back)
	e.daemonSays(wire.TermDelivered{DeliveryID: daemonDeliveryID(d), Generation: d.Generation, Outcome: wire.DeliverDelivered})
	e.waitDelivery(back, "原生记录配对后送达", func(d sessionDelivery) bool {
		return d.State == "done" && d.Outcome == wire.DeliverDelivered
	})
	for _, frame := range collectDaemonFrames(e.dc) {
		if frame.Type == wire.TypeTermInput {
			t.Fatalf("强制送达后不应重复写入：%+v", frame)
		}
	}

	// Claude 自动提交排队消息并跑完下一轮后，云鸢按正常轮末方式放行待发送队首。
	next := e.list().Items[0].ID
	e.turnDone("completed")
	if d, ok := e.delivery(next); !ok || d.State == "failed" {
		t.Fatalf("这一轮结束应送待发送队首：%+v ok=%v", d, ok)
	}
	// 用户自己按停止的那次 cancelled 结束照旧停住。
	e.turnStarts()
	e.turnDone("cancelled")
	if l := e.list(); l.Mode != wire.StagedModeHeld {
		t.Fatalf("用户停下这一轮，排队条应停住，got %s", l.Mode)
	}

	// OpenCode（KZ2 Q3）：第一次 Esc 只提示，强制送达写两帧 ESC，间隔至少 openCodeForceEscGap。
	seedTUISession(t, e.app, "M1", "s-oc", "opencode")
	e.sid = "s-oc"
	e.turnStarts()
	if code, out := e.call(http.MethodPost, "", map[string]any{"id": "oc1", "text": "插一句"}); code != http.StatusAccepted {
		t.Fatalf("OpenCode 忙时应进待发送，got %d %v", code, out)
	}
	if code, out := e.call(http.MethodPost, "/oc1/send", map[string]any{"rev": e.rev}); code != http.StatusOK {
		t.Fatalf("OpenCode 立即发送 %d %v", code, out)
	}
	e.intoNativeQueue("oc1")
	collectDaemonFrames(e.dc)
	began := time.Now()
	if code, body := e.force("oc-k1"); code != http.StatusOK || time.Since(began) < openCodeForceEscGap {
		t.Fatalf("OpenCode 强制送达 %d %s，用时 %v", code, body, time.Since(began))
	}
	var keys []string
	for _, f := range collectDaemonFrames(e.dc) {
		var in wire.TermInput
		if f.Type == wire.TypeTermInput && f.Decode(&in) == nil {
			keys = append(keys, in.SessionID+":"+in.DataB64)
		} else if f.Type == wire.TypeTermQueueWithdraw || f.Type == wire.TypeSessionStop {
			t.Fatalf("强制送达不该下发 %s", f.Type)
		}
	}
	if strings.Join(keys, ",") != "s-oc:"+escB64+",s-oc:"+escB64 {
		t.Fatalf("OpenCode 应恰好两帧 ESC：%v", keys)
	}
}

// 撤回没确认（落「请求撤回」时记录已经变了）：网页与 MCP 都如实回 withdraw_unconfirmed，不下发撤回帧。
func TestWithdrawUnconfirmedSaysSo(t *testing.T) {
	e := newStagedCoreEnv(t)
	if code, out := e.call(http.MethodPost, "", map[string]any{"id": "m1", "text": "先看测试"}); code != http.StatusAccepted {
		t.Fatalf("发送 %d %v", code, out)
	}
	if code, out := e.call(http.MethodPost, "/m1/send", map[string]any{"rev": e.rev}); code != http.StatusOK {
		t.Fatalf("立即发送 %d %v", code, out)
	}
	d, ok := e.delivery("m1")
	if !ok {
		t.Fatal("m1 没有交给送达入口")
	}
	did := daemonDeliveryID(d)
	e.daemonSays(wire.TermDelivered{DeliveryID: did, Outcome: wire.DeliverReady})
	gen := e.awaitGeneration(did)
	e.daemonSays(wire.TermDelivered{DeliveryID: did, Generation: gen, Outcome: wire.DeliverWritten})
	e.waitDelivery("m1", "应记为已写入", func(d sessionDelivery) bool { return d.State == "done" && d.Outcome == wire.DeliverWritten })
	collectDaemonFrames(e.dc)

	// 时钟接缝：handler 读出记录之后、写入之前，让记录在它手里过期（别处把它改回了在途）。
	store := e.app.deliveries
	key := deliveryKey("user-"+stagedCoreUser, e.sid, "m1")
	setState := func(state string) {
		if store.mu.TryLock() {
			row := store.deliveries[key]
			row.State = state
			store.deliveries[key] = row
			store.mu.Unlock()
		}
	}
	later := time.Now().Add(2 * writtenWithdrawAfter)
	store.now = func() time.Time { setState("inflight"); return later }

	req := httptest.NewRequest(http.MethodDelete, "/v1/sessions/"+e.sid+"/messages/m1", nil)
	req.Header.Set("Authorization", "Bearer "+stagedCoreUser)
	w := httptest.NewRecorder()
	e.r.ServeHTTP(w, req)
	if w.Code != http.StatusGatewayTimeout || !strings.Contains(w.Body.String(), `"withdraw_unconfirmed"`) {
		t.Fatalf("网页撤回应 504 withdraw_unconfirmed，got %d %s", w.Code, w.Body.String())
	}
	setState("done")
	_, err := e.app.sessionToolWrite(context.Background(), "user-"+stagedCoreUser, sessiontools.Withdraw, json.RawMessage(`{"sessionId":"s1","deliveryId":"m1"}`))
	if err == nil || err.Error() != "withdraw_unconfirmed" || mcpErrorText(err) == err.Error() {
		t.Fatalf("MCP 撤回应回 withdraw_unconfirmed 并带说明，got %v / %q", err, mcpErrorText(err))
	}
	for _, f := range collectDaemonFrames(e.dc) {
		if f.Type == wire.TypeTermDeliveryCancel {
			t.Fatal("撤回没确认时不该下发撤回帧")
		}
	}
}
