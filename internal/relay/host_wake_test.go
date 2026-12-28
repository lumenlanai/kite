package relay

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

// 主持不再挂着等：成员有实质进展时，云鸢把提醒送进主持的对话。要紧的插进主持正在做的这一轮，
// 其余等这一轮做完再送；没有进展不送，说的事已经不成立的不送。等待工具整套下线。

// hostWakeFixture：代号会话「sLead 主持、sMember 成员」，主持此刻正在一轮里。
func hostWakeFixture(t *testing.T, join bool) (*App, *wsConn, string, string) {
	t.Helper()
	a := newTestApp()
	dc := seedOwnedMachine(a, "userA", "m1", "")
	dc.memberEventsCap, dc.termDeliverJoinCap, dc.termDeliverNativeQueueCap = true, join, join
	id := seedCodenameTask(t, a, "唤醒主持")
	b, ok := a.prepareTurnStarted("sLead")
	if !ok {
		t.Fatal("cannot open the host turn")
	}
	collectDaemonFrames(dc)
	return a, dc, id, b.Generation
}

func hostNotices(t *testing.T, dc *wsConn) []wire.MemberNotice {
	t.Helper()
	var out []wire.MemberNotice
	for _, f := range collectDaemonFrames(dc) {
		var n wire.MemberNotice
		if f.Type == wire.TypeMemberNotice && f.Decode(&n) == nil && n.SessionID == "sLead" {
			out = append(out, n)
		}
	}
	return out
}

func endTurn(t *testing.T, a *App, session, generation string) {
	t.Helper()
	a.handleDaemonFrame("m1", mustFrame(t, wire.TypeTurnDone, wire.TurnDone{SessionID: session, Generation: generation, Code: "completed", Message: "做完了"}))
}

// W1：成员停下等人、声明失败、协理路检查没过——主持正忙也立即并进它这一轮，不靠主持去等。
// 协理路的成员对话已经收起时，提醒照样按路找到主持（不再当成「成员不在了」丢掉）。
func TestActionHostUrgentNoticeJoinsRunningTurn(t *testing.T) {
	for _, tc := range []struct {
		name string
		act  func(t *testing.T, a *App, id string)
	}{
		{"member waits for approval", func(t *testing.T, a *App, _ string) {
			a.handleDaemonFrame("m1", mustFrame(t, wire.TypeSessionBlocked, wire.SessionBlocked{SessionID: "sMember", Blocked: true, Tool: "approval", Source: "vendor-hook"}))
		}},
		{"member reports failure", func(t *testing.T, a *App, _ string) {
			mem, _ := a.sessions.Get("sMember")
			if err := a.storeLoopEventContext(context.Background(), "userA", sessiontools.EventSessionStatus, &mem, "", "", map[string]any{"state": sessiontools.StatusFailed, "summary": "构建一直失败"}, "status-failed"); err != nil {
				t.Fatal(err)
			}
		}},
		{"lane check fails after the member is folded", func(t *testing.T, a *App, id string) {
			row := laneGitRow{Owner: "userA", TaskID: id, LaneKey: "J", Repo: "acme/repo", Branch: "main", HeadSHA: strings.Repeat("b", 40), CIState: laneGitCIStateFailure}
			slot := laneGitPending{Head: row.HeadSHA, SourceEventID: "ci-failed", At: time.Now()}
			if err := a.emitLaneGitEvent(context.Background(), row, laneGitEventCI, slot); err != nil {
				t.Fatal(err)
			}
			a.sessions.Delete("sMember")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, dc, id, hostTurn := hostWakeFixture(t, true)
			tc.act(t, a, id)
			if err := a.dispatchMemberNotices(context.Background()); err != nil {
				t.Fatal(err)
			}
			got := hostNotices(t, dc)
			if len(got) != 1 || !got[0].Join || !got[0].NativeQueue || got[0].Generation != hostTurn || strings.TrimSpace(got[0].Text) == "" || strings.Contains(got[0].Text, "：。") {
				t.Fatalf("urgent notice must join the running host turn: %+v", got)
			}
			if host, _ := a.sessions.Get("sLead"); host.Phase != wire.PhaseTurnRunning || host.PhaseGeneration != hostTurn {
				t.Fatalf("an interjection must not open another turn: %+v", host)
			}
			// 电脑端回「忙」后这一轮经可靠通道结束：不等退避，下一遍就送到。
			a.noteMemberNoticeReceipt("m1", wire.MemberNoticeReceipt{SessionID: "sLead", NoticeID: got[0].NoticeID, Generation: hostTurn, Status: "busy"})
			done := mustFrame(t, wire.TypeTurnDone, wire.TurnDone{SessionID: "sLead", Generation: hostTurn, Code: "completed"})
			if err := a.applyReliableTurnDone(context.Background(), TerminalInboxEvent{MachineID: "m1", DeliveryID: "host-end", SessionID: "sLead", Type: wire.TypeTurnDone, Frame: done, ReceivedAt: time.Now()}); err != nil {
				t.Fatal(err)
			}
			if err := a.dispatchMemberNotices(context.Background()); err != nil {
				t.Fatal(err)
			}
			if again := hostNotices(t, dc); len(again) != 1 || again[0].Generation == hostTurn {
				t.Fatalf("notice after the busy host turn ended = %+v, want one new turn at once", again)
			}
		})
	}
}

// W2：成员做完一轮是普通进展，主持忙时不打断；主持这一轮做完后另起一轮送到，只送一次。
func TestActionHostRoutineNoticeQueuesUntilTurnEnds(t *testing.T) {
	a, dc, _, hostTurn := hostWakeFixture(t, true)
	ctx := context.Background()
	member, ok := a.prepareTurnStarted("sMember")
	if !ok {
		t.Fatal("cannot open the member turn")
	}
	endTurn(t, a, "sMember", member.Generation)
	for range 2 {
		if err := a.dispatchMemberNotices(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if got := hostNotices(t, dc); len(got) != 0 {
		t.Fatalf("routine progress interrupted a busy host: %+v", got)
	}
	endTurn(t, a, "sLead", hostTurn)
	if err := a.dispatchMemberNotices(ctx); err != nil {
		t.Fatal(err)
	}
	got := hostNotices(t, dc)
	if len(got) != 1 || got[0].Join || got[0].Generation == "" || got[0].Generation == hostTurn {
		t.Fatalf("routine progress must arrive as a new host turn after the busy one: %+v", got)
	}
	if err := a.dispatchMemberNotices(ctx); err != nil {
		t.Fatal(err)
	}
	if again := hostNotices(t, dc); len(again) != 0 {
		t.Fatalf("notice sent twice: %+v", again)
	}
}

// W3：一轮结束时后台还在跑——后台做完才报「做完了」一次；一直在跑，满一小时、没开新一轮才报一次没有新动静。
// 没到点、没进展，什么都不送。
func TestBackgroundTurnEndReportsOnlyWhenStuck(t *testing.T) {
	quiet, stuck := memberFollowupQuiet, memberBackgroundQuietAfter
	t.Cleanup(func() { memberFollowupQuiet, memberBackgroundQuietAfter = quiet, stuck })
	memberFollowupQuiet = 0
	for _, tc := range []struct {
		name       string
		shells     int
		finish     bool
		stuckAfter time.Duration
		want       string
		watching   bool // 成员把等待交给了云鸢托管观察：它在等，不是卡住
	}{
		{"background finishes", 2, true, time.Hour, followupReasonBackgroundDone, false},
		{"still running within the hour", 2, false, time.Hour, "", false},
		{"still running past the hour", 2, false, 0, followupReasonBackground, false},
		{"count never reported past the hour", 0, false, 0, followupReasonBackground, false},
		{"watching a command past the hour", 2, false, 0, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			memberBackgroundQuietAfter = tc.stuckAfter
			a := newTestApp()
			seedOwnedMachine(a, "alice", "M1", "")
			seedTUISession(t, a, "M1", "s-host", "codex")
			a.sessions.NoteDispatch("s-mem", sessionDispatch{BySession: "s-host"})
			seedTUISession(t, a, "M1", "s-mem", "codex")
			a.sessions.SetBackgroundShells("s-mem", tc.shells)
			if tc.watching {
				seedRunningWatch(t, a, "alice", "s-mem")
			}
			a.memberFollowups.resumed = true
			ctx := context.Background()
			mem, _ := a.sessions.Get("s-mem")
			if err := a.storeLoopEventContext(ctx, "alice", sessiontools.EventSessionBackground, &mem, "", "", map[string]any{"background": []any{map[string]any{"command": "go test ./..."}}}, "bg"); err != nil {
				t.Fatal(err)
			}
			a.stepMemberFollowups(ctx)
			if tc.finish {
				a.sessions.SetBackgroundShells("s-mem", 0)
			}
			for range 3 {
				a.stepMemberFollowups(ctx)
			}
			events, err := a.agentEvents.ListAgentEvents(ctx, "alice", 0, 100)
			if err != nil {
				t.Fatal(err)
			}
			var reasons []string
			for _, ev := range events {
				if ev.Kind == sessiontools.EventSessionIdle && ev.SessionID == "s-mem" {
					reason, _ := eventDetail(ev)["reason"].(string)
					reasons = append(reasons, reason)
				}
			}
			if want := slices.DeleteFunc([]string{tc.want}, func(s string) bool { return s == "" }); !slices.Equal(reasons, want) {
				t.Fatalf("follow-up reports = %q, want %q", reasons, want)
			}
		})
	}
}

// W4：提醒排着队时它说的事已经不成立——交审已被裁定、成员已经不等了、成员又开始了新的一轮——主持忙完后也不再送。
// 这台电脑接不了并入（join=false），要紧的提醒也退回排队，正好让它们在队里等到复核。
func TestMemberNoticeRecheckDropsResolved(t *testing.T) {
	for _, tc := range []struct {
		name    string
		queue   func(t *testing.T, a *App, id string) string
		resolve func(t *testing.T, a *App, id, ref string)
	}{
		{"submission decided", func(t *testing.T, a *App, id string) string {
			raw, _ := json.Marshal(map[string]any{"actionId": id, "laneKey": "J", "kind": "report", "payload": map[string]any{"title": "交付报告", "artifacts": []submissionArtifact{{Kind: "pr", Ref: "https://github.com/lumenlanai/kite/pull/7"}}}, "idempotencyKey": "wake-submit"})
			out, err := a.agentToolCall(context.Background(), localSessionAgent("userA", "sMember"), sessiontools.SubmitForReview, raw)
			if err != nil {
				t.Fatal(err)
			}
			return out.(submitReceipt).SubmissionID
		}, func(t *testing.T, a *App, id, ref string) {
			raw, _ := json.Marshal(decideSubmissionArgs{dossierTarget: dossierTarget{ActionID: id}, SubmissionID: ref, ExpectedVersion: 1, Decision: "pass", IdempotencyKey: "wake-pass"})
			if _, err := a.agentToolCall(context.Background(), localSessionAgent("userA", "sLead"), sessiontools.DecideSubmission, raw); err != nil {
				t.Fatal(err)
			}
		}},
		{"member no longer waiting", func(t *testing.T, a *App, _ string) string {
			// 等授权发生在成员的一轮里。
			if _, ok := a.prepareTurnStarted("sMember"); !ok {
				t.Fatal("cannot open the member turn")
			}
			a.handleDaemonFrame("m1", mustFrame(t, wire.TypeSessionBlocked, wire.SessionBlocked{SessionID: "sMember", Blocked: true, Tool: "approval", Source: "vendor-hook"}))
			return ""
		}, func(t *testing.T, a *App, _, _ string) {
			a.handleDaemonFrame("m1", mustFrame(t, wire.TypeSessionBlocked, wire.SessionBlocked{SessionID: "sMember", Blocked: false, Source: "vendor-hook"}))
		}},
		{"member started another turn", func(t *testing.T, a *App, _ string) string {
			b, _ := a.prepareTurnStarted("sMember")
			endTurn(t, a, "sMember", b.Generation)
			return ""
		}, func(t *testing.T, a *App, _, _ string) {
			if _, ok := a.prepareTurnStarted("sMember"); !ok {
				t.Fatal("cannot open the next member turn")
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, dc, id, hostTurn := hostWakeFixture(t, false)
			ctx := context.Background()
			ref := tc.queue(t, a, id)
			if err := a.dispatchMemberNotices(ctx); err != nil {
				t.Fatal(err)
			}
			if got := hostNotices(t, dc); len(got) != 0 {
				t.Fatalf("notice reached a host that cannot take an interjection: %+v", got)
			}
			tc.resolve(t, a, id, ref)
			endTurn(t, a, "sLead", hostTurn)
			for range 2 {
				if err := a.dispatchMemberNotices(ctx); err != nil {
					t.Fatal(err)
				}
			}
			if got := hostNotices(t, dc); len(got) != 0 {
				t.Fatalf("resolved notice was still sent: %+v", got)
			}
		})
	}
}

// W5：等待工具从两个入口的清单里撤下；照旧按名字调用的立即拿到指向推送的结构化原因，不阻塞。
// 查询成员动态时带等待参数也立即返回。
func TestWaitEventsRetired(t *testing.T) {
	app, router := newEnrollApp()
	caller := agentCredential{ID: "ac_wait_retired", Owner: "user-alice", Scopes: agentScopes}
	token := seedManagementCredential(t, app, caller)
	for _, tool := range append(append(app.agentMCPTools(caller), app.userSessionTools()...), sessiontools.LoopTools(true)...) {
		if tool.Name == sessiontools.WaitEvents {
			t.Fatalf("retired tool still listed: %s", tool.Name)
		}
	}
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": sessiontools.ToolCallParams{Name: sessiontools.WaitEvents, Arguments: json.RawMessage(`{"wait_seconds":540}`)}})
	for _, bearer := range []string{"alice", token} {
		req := httptest.NewRequest(http.MethodPost, "/v1/mcp", strings.NewReader(string(body)))
		reply := httptest.NewRecorder()
		relaytestHTTP(router, bearer).ServeHTTP(reply, req)
		var rpc struct {
			Result struct {
				IsError           bool           `json:"isError"`
				StructuredContent map[string]any `json:"structuredContent"`
			}
		}
		if reply.Code != http.StatusOK || json.Unmarshal(reply.Body.Bytes(), &rpc) != nil || !rpc.Result.IsError ||
			rpc.Result.StructuredContent["error"] != sessiontools.ErrToolRetired || rpc.Result.StructuredContent["replacedBy"] != "push" {
			t.Fatalf("retired call over /v1/mcp: %d %s", reply.Code, reply.Body)
		}
	}

	a := newTestApp()
	seedOwnedMachine(a, "alice", "M1", "")
	seedTUISession(t, a, "M1", "s-host", "codex")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	local := localSessionAgent("alice", "s-host")
	_, err := a.agentToolCall(ctx, local, sessiontools.WaitEvents, json.RawMessage(`{"wait_seconds":540}`))
	var retired *sessiontools.RetiredToolError
	if !errors.As(err, &retired) || ctx.Err() != nil {
		t.Fatalf("in-conversation call must return the retired reason at once: %v", err)
	}
	out, err := a.agentToolCall(ctx, local, sessiontools.ListMemberEvents, json.RawMessage(`{"wait_seconds":540}`))
	page, _ := out.(map[string]any)
	if err != nil || ctx.Err() != nil || page["wait"] != "retired" {
		t.Fatalf("list_member_events must not wait: %+v %v", out, err)
	}
}

// W5：成员一轮是怎么结束的，主持就收到什么：自己报错停下是「报错中断」并插进主持这一轮；正常做完、
// 被叫停照旧；额度这类模型停下照旧。同一轮重放只记一条。
func TestMemberTurnEndReportsErrorOnce(t *testing.T) {
	secret := "sk-ant-api03-" + strings.Repeat("A1b2", 24)
	// 电脑端实际发出的形态：顶层没有文字，原话在 Data 里。
	inner, _ := json.Marshal(wire.TurnFailure{Code: -32603, Message: "upstream refused " + secret + "\n\tat stack frame"})
	broken := wire.TurnDone{Code: "agent_error", Failure: &wire.TurnFailure{Code: -32603, Data: inner}}
	quiet := memberNoticeDebounce
	t.Cleanup(func() { memberNoticeDebounce = quiet })
	memberNoticeDebounce = 0
	for _, tc := range []struct {
		name         string
		done         wire.TurnDone
		reliable     bool
		setup        string
		kind, notice string
	}{
		{name: "error", done: broken, kind: sessiontools.EventSessionStatus, notice: "报错中断了：upstream refused"},
		{name: "error without text, reliable", done: wire.TurnDone{Code: wire.DSRErrorAgentQuotaExhausted}, reliable: true, kind: sessiontools.EventSessionStatus, notice: "报错中断了：智能体的额度用完了"},
		{name: "host only wants turn ends", done: wire.TurnDone{Code: "refusal"}, setup: "turn ends only", kind: sessiontools.EventSessionStatus, notice: "报错中断了：模型拒绝回答"},
		{name: "interrupted by a new message", done: broken, setup: "moved on", kind: sessiontools.EventSessionStatus},
		{name: "completed", done: wire.TurnDone{Code: "completed", Message: "做完了"}, reliable: true, kind: sessiontools.EventSessionIdle, notice: "这一轮做完了"},
		{name: "interrupted in the terminal", done: wire.TurnDone{Code: "cancelled"}, kind: sessiontools.EventSessionIdle, notice: "这一轮做完了"},
		{name: "stopped by request, answered with an error", done: broken, setup: "stop", kind: sessiontools.EventSessionIdle, notice: "这一轮做完了"},
		{name: "stop never left, then a real error", done: broken, setup: "offline stop", kind: sessiontools.EventSessionStatus, notice: "报错中断了：upstream refused"},
		{name: "model stop", done: wire.TurnDone{ModelStop: &wire.ModelStop{Vendor: "claude-code", Class: wire.ModelStopClassGeneral, Code: wire.ModelStopCodeQuota, At: time.Now().UTC().Format(time.RFC3339Nano)}}, reliable: true, kind: sessiontools.EventSessionStalledByModel},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, dc, id, hostTurn := hostWakeFixture(t, true)
			ctx := context.Background()
			turn, ok := a.prepareTurnStarted("sMember")
			if !ok {
				t.Fatal("cannot open the member turn")
			}
			switch tc.setup {
			case "stop":
				if code := a.stopSessionAs("userA", "", "", "sMember", ""); code != "" {
					t.Fatalf("stop = %s", code)
				}
			case "offline stop":
				a.hub.removeDaemon("m1", dc)
				if code := a.stopSessionAs("userA", "", "", "sMember", ""); code != "machine_offline" {
					t.Fatalf("stop = %s", code)
				}
				a.hub.addDaemon("m1", dc)
			case "turn ends only":
				if err := a.memberPrefs.set(ctx, "userA", memberEventPrefs{TaskID: id, Events: []string{sessiontools.EventSessionIdle}, Version: 2}); err != nil {
					t.Fatal(err)
				}
			}
			done := tc.done
			done.SessionID, done.Generation = "sMember", turn.Generation
			frame := mustFrame(t, wire.TypeTurnDone, done)
			for range 2 {
				if !tc.reliable {
					a.handleDaemonFrame("m1", frame)
				} else if err := a.applyReliableTurnDone(ctx, TerminalInboxEvent{MachineID: "m1", DeliveryID: "turn-end", SessionID: "sMember", Type: wire.TypeTurnDone, Frame: frame, ReceivedAt: time.Now()}); err != nil {
					t.Fatal(err)
				}
			}
			events, err := a.agentEvents.ListAgentEvents(ctx, "userA", 0, 100)
			if err != nil {
				t.Fatal(err)
			}
			var kinds []string
			for _, ev := range events {
				if ev.SessionID == "sMember" {
					kinds = append(kinds, ev.Kind)
				}
			}
			if !slices.Equal(kinds, []string{tc.kind}) {
				t.Fatalf("member events = %v, want only %s", kinds, tc.kind)
			}
			failed := tc.kind == sessiontools.EventSessionStatus
			if tc.setup == "moved on" {
				if _, ok := a.prepareTurnStarted("sMember"); !ok {
					t.Fatal("cannot open the next member turn")
				}
				if err := a.dispatchMemberNotices(ctx); err != nil {
					t.Fatal(err)
				}
				if got := hostNotices(t, dc); len(got) != 0 {
					t.Fatalf("notice about a member that is already working again: %+v", got)
				}
				return
			}
			if tc.notice == "" {
				return
			}
			if !failed {
				endTurn(t, a, "sLead", hostTurn)
			}
			if err := a.dispatchMemberNotices(ctx); err != nil {
				t.Fatal(err)
			}
			got := hostNotices(t, dc)
			if len(got) != 1 || got[0].Join != failed || !strings.Contains(got[0].Text, tc.notice) ||
				strings.Contains(got[0].Text, secret) || strings.Contains(got[0].Text, "stack frame") || strings.Contains(got[0].Text, "它自己说的") {
				t.Fatalf("host notice = %+v, want %q", got, tc.notice)
			}
		})
	}
}

// 发过的提醒要再送时，先问电脑端写过没有：写过就不另开一轮。
func TestIssuedNoticeIsConfirmedBeforeAnotherTurn(t *testing.T) {
	ctx := context.Background()
	dispatch := func(t *testing.T, a *App) {
		t.Helper()
		if err := a.dispatchMemberNotices(ctx); err != nil {
			t.Fatal(err)
		}
	}
	var action string
	// joined 让一条提醒并进主持正在做的这一轮。
	joined := func(t *testing.T) (*App, *wsConn, wire.MemberNotice, string) {
		t.Helper()
		a, dc, id, hostTurn := hostWakeFixture(t, true)
		action = id
		a.handleDaemonFrame("m1", mustFrame(t, wire.TypeSessionBlocked, wire.SessionBlocked{SessionID: "sMember", Blocked: true, Tool: "approval", Source: "vendor-hook"}))
		dispatch(t, a)
		got := hostNotices(t, dc)
		if len(got) != 1 || !got[0].Join {
			t.Fatalf("notice did not join the host turn: %+v", got)
		}
		return a, dc, got[0], hostTurn
	}
	// asked 断言主持空闲后只发出一帧不带轮次的确认。
	asked := func(t *testing.T, a *App, dc *wsConn, first wire.MemberNotice) {
		t.Helper()
		for range 3 {
			dispatch(t, a)
		}
		got := hostNotices(t, dc)
		if len(got) != 1 || got[0].NoticeID != first.NoticeID || got[0].Generation != "" || got[0].Join {
			t.Fatalf("idle host got %+v, want one confirmation of %s", got, first.NoticeID)
		}
	}
	answer := func(a *App, n wire.MemberNotice, generation, status string) {
		a.noteMemberNoticeReceipt("m1", wire.MemberNoticeReceipt{SessionID: "sLead", NoticeID: n.NoticeID, Generation: generation, Status: status})
	}
	// done 断言提醒已落定：不再有帧、主持没有在跑空轮、没有还开着的行。
	done := func(t *testing.T, a *App, dc *wsConn) {
		t.Helper()
		for range 3 {
			dispatch(t, a)
		}
		host, _ := a.sessions.Get("sLead")
		rows, err := a.pendingMemberNotices(ctx)
		if got := hostNotices(t, dc); err != nil || len(got) != 0 || host.Phase == wire.PhaseTurnRunning || len(rows) != 0 {
			t.Fatalf("after delivery: frames=%+v host=%s open rows=%+v err=%v", got, host.Phase, rows, err)
		}
	}
	t.Run("already taken", func(t *testing.T) {
		a, dc, first, hostTurn := joined(t)
		answer(a, first, hostTurn, "busy")
		endTurn(t, a, "sLead", hostTurn)
		asked(t, a, dc, first)
		answer(a, first, "", "injected")
		done(t, a, dc)
	})
	t.Run("same words after the goal changes", func(t *testing.T) {
		a, dc, first, hostTurn := joined(t)
		answer(a, first, hostTurn, "busy")
		head, err := a.loadCodenameTask(ctx, "userA", action)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := a.updateActionDossier(ctx, "userA", userActor, action, head.DossierRev, []dossierOp{{Op: dossierOpSetGoal, Text: "# 目标\n先把第二件事做完"}}); err != nil {
			t.Fatal(err)
		}
		endTurn(t, a, "sLead", hostTurn)
		asked(t, a, dc, first)
		answer(a, first, "", "busy")
		dispatch(t, a)
		if got := hostNotices(t, dc); len(got) != 1 || got[0].NoticeID != first.NoticeID || got[0].Text != first.Text {
			t.Fatalf("resend = %+v, want the same words as %q", got, first.Text)
		}
	})
	t.Run("already taken before the batch changes", func(t *testing.T) {
		a, dc, first, hostTurn := joined(t)
		answer(a, first, hostTurn, "busy")
		// 第二位成员也停下等人：批次换了编号，主持还在同一轮。
		a.sessions.NoteDispatch("sOther", sessionDispatch{BySession: "sLead", Goal: "K 实现", TaskID: action, TaskRole: taskRoleMember, TaskLane: "K"})
		seedTUISession(t, a, "m1", "sOther", "claude-code")
		if _, err := a.dossier.UpsertLane(ctx, ActionLane{TaskID: action, Owner: "userA", LaneKey: "K", Title: "K 实现", Status: laneStatusRunning, SessionID: "sOther", UpdatedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
		collectDaemonFrames(dc)
		a.memberQueue.mu.Lock() // 上一次回忙的退避到点（主持这一轮还没结束，不会被提前清掉）。
		delete(a.memberQueue.retry, "sLead")
		a.memberQueue.mu.Unlock()
		a.handleDaemonFrame("m1", mustFrame(t, wire.TypeSessionBlocked, wire.SessionBlocked{SessionID: "sOther", Blocked: true, Tool: "approval", Source: "vendor-hook"}))
		dispatch(t, a)
		got := hostNotices(t, dc)
		if len(got) != 1 || got[0].NoticeID != first.NoticeID || got[0].Generation != "" || got[0].Join {
			t.Fatalf("got %+v, want the earlier batch confirmed first", got)
		}
		answer(a, first, "", "injected")
		dispatch(t, a)
		got = hostNotices(t, dc)
		if len(got) != 1 || !got[0].Join || got[0].NoticeID == first.NoticeID || len(got[0].Entries) != 1 || got[0].Entries[0].ID == first.Entries[0].ID {
			t.Fatalf("got %+v, want only the new event", got)
		}
	})
	// lost 让上一次发送过了回执时限（30 秒）。
	lost := func(a *App) {
		a.memberQueue.mu.Lock()
		defer a.memberQueue.mu.Unlock()
		for id, at := range a.memberQueue.legacySent {
			a.memberQueue.legacySent[id] = at.Add(-31 * time.Second)
		}
	}
	t.Run("receipt lost", func(t *testing.T) {
		a, dc, first, hostTurn := joined(t)
		lost(a)
		endTurn(t, a, "sLead", hostTurn)
		asked(t, a, dc, first)
		answer(a, first, hostTurn, "busy") // 更早那次发送的回执晚到：不算确认结果
		dispatch(t, a)
		if got := hostNotices(t, dc); len(got) != 0 {
			t.Fatalf("a late receipt answered the confirmation: %+v", got)
		}
		answer(a, first, "", "busy")
		for range 3 {
			dispatch(t, a)
		}
		got := hostNotices(t, dc)
		if len(got) != 1 || got[0].Join || got[0].Generation == "" || got[0].Generation == hostTurn {
			t.Fatalf("idle host got %+v, want the notice resent once in a new turn", got)
		}
		answer(a, got[0], got[0].Generation, "injected")
		host, _ := a.sessions.Get("sLead")
		if rows, err := a.pendingMemberNotices(ctx); err != nil || len(rows) != 0 || host.PhaseGeneration != got[0].Generation {
			t.Fatalf("resent notice did not settle: rows=%+v host=%s err=%v", rows, host.PhaseGeneration, err)
		}
	})
	for _, mode := range []string{"joined turn", "new turn"} {
		t.Run("never answered/"+mode, func(t *testing.T) {
			var a *App
			var dc *wsConn
			sent := 0
			if mode == "joined turn" {
				a, dc, _, _ = joined(t)
				sent = 1
			} else {
				var hostTurn string
				a, dc, _, hostTurn = hostWakeFixture(t, true)
				endTurn(t, a, "sLead", hostTurn)
				a.handleDaemonFrame("m1", mustFrame(t, wire.TypeSessionBlocked, wire.SessionBlocked{SessionID: "sMember", Blocked: true, Tool: "approval", Source: "vendor-hook"}))
			}
			for range memberNoticeMaxTries + 5 {
				dispatch(t, a)
				sent += len(hostNotices(t, dc))
				lost(a)
			}
			rows, err := a.pendingMemberNotices(ctx)
			if err != nil || sent != memberNoticeMaxTries || len(rows) != 0 {
				t.Fatalf("sent %d times, want %d; open rows=%+v err=%v", sent, memberNoticeMaxTries, rows, err)
			}
			if state, _ := a.memberQueue.stateOf("sMember"); state.Status != "gave_up" {
				t.Fatalf("member reminder state = %+v, want gave_up", state)
			}
		})
	}
	t.Run("busy restart stays unregistered until idle confirmation", func(t *testing.T) {
		a := newTestApp()
		dc := seedOwnedMachine(a, "userA", "m1", "")
		dc.memberEventsCap, dc.termDeliverJoinCap = true, false
		seedTUISession(t, a, "m1", "sLead", "claude-code")
		a.sessions.NoteDispatch("sMember", sessionDispatch{BySession: "sLead"})
		seedTUISession(t, a, "m1", "sMember", "claude-code")
		a.handleDaemonFrame("m1", mustFrame(t, wire.TypeSessionBlocked, wire.SessionBlocked{SessionID: "sMember", Blocked: true, Tool: "approval", Source: "vendor-hook"}))
		dispatch(t, a)
		first := hostNotices(t, dc)
		if len(first) != 1 || first[0].Generation == "" || first[0].Join {
			t.Fatalf("initial notice = %+v", first)
		}
		q := newMemberNoticeQueue()
		q.rows = a.memberQueue.rows
		a.memberQueue, a.declared = q, &declaredStatuses{}
		dispatch(t, a)
		a.memberQueue.mu.Lock()
		_, registered := a.memberQueue.registered[first[0].NoticeID]
		a.memberQueue.mu.Unlock()
		if registered {
			t.Fatalf("busy restart polluted registered with %s", first[0].NoticeID)
		}
		if got := hostNotices(t, dc); len(got) != 0 {
			t.Fatalf("busy restart sent a frame: %+v", got)
		}
		endTurn(t, a, "sLead", first[0].Generation)
		dispatch(t, a)
		got := hostNotices(t, dc)
		if len(got) != 1 || got[0].NoticeID != first[0].NoticeID || got[0].Generation != "" || got[0].Join {
			t.Fatalf("idle restart got %+v, want one confirmation of %s", got, first[0].NoticeID)
		}
		if host, _ := a.sessions.Get("sLead"); host.Phase == wire.PhaseTurnRunning {
			t.Fatalf("idle restart opened a turn: %+v", host)
		}
	})
	t.Run("turn ended before join waits for confirmation", func(t *testing.T) {
		a, dc, _, hostTurn := hostWakeFixture(t, true)
		a.handleDaemonFrame("m1", mustFrame(t, wire.TypeSessionBlocked, wire.SessionBlocked{SessionID: "sMember", Blocked: true, Tool: "approval", Source: "vendor-hook"}))
		if err := a.collectMemberNotices(ctx); err != nil {
			t.Fatal(err)
		}
		rows, err := a.pendingMemberNotices(ctx)
		if err != nil || len(rows) != 1 {
			t.Fatalf("pending rows = %+v err=%v", rows, err)
		}
		target, _ := a.sessions.Get("sLead")
		id := noticeBatchPrefix + "sLead:" + strconv.FormatUint(rows[0].Event.Cursor, 10)
		endTurn(t, a, "sLead", hostTurn)
		if err := a.sendMemberNoticeBatch(ctx, target, "userA", "sLead", rows, id, true, turnStartBoundary{}, false); err != nil {
			t.Fatal(err)
		}
		if got := hostNotices(t, dc); len(got) != 0 {
			t.Fatalf("stale snapshot sent a frame: %+v", got)
		}
		if host, _ := a.sessions.Get("sLead"); host.Phase == wire.PhaseTurnRunning {
			t.Fatalf("stale snapshot opened a turn: %+v", host)
		}
		dispatch(t, a)
		got := hostNotices(t, dc)
		if len(got) != 1 || got[0].NoticeID != id || got[0].Generation != "" || got[0].Join {
			t.Fatalf("idle rescan got %+v, want one confirmation of %s", got, id)
		}
		if host, _ := a.sessions.Get("sLead"); host.Phase == wire.PhaseTurnRunning {
			t.Fatalf("idle rescan opened a turn: %+v", host)
		}
	})
	t.Run("confirmation gives up its own batch", func(t *testing.T) {
		a, dc, first, hostTurn := joined(t)
		answer(a, first, hostTurn, "busy")
		endTurn(t, a, "sLead", hostTurn)
		asked(t, a, dc, first)
		a.sessions.NoteDispatch("sOther", sessionDispatch{BySession: "sLead", Goal: "K 实现", TaskID: action, TaskRole: taskRoleMember, TaskLane: "K"})
		seedTUISession(t, a, "m1", "sOther", "claude-code")
		if _, err := a.dossier.UpsertLane(ctx, ActionLane{TaskID: action, Owner: "userA", LaneKey: "K", Title: "K 实现", Status: laneStatusRunning, SessionID: "sOther", UpdatedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
		a.memberQueue.mu.Lock()
		delete(a.memberQueue.retry, "sLead")
		a.memberQueue.mu.Unlock()
		a.handleDaemonFrame("m1", mustFrame(t, wire.TypeSessionBlocked, wire.SessionBlocked{SessionID: "sOther", Blocked: true, Tool: "approval", Source: "vendor-hook"}))
		dispatch(t, a)
		if got := hostNotices(t, dc); len(got) != 0 {
			t.Fatalf("confirmation in flight sent %+v", got)
		}
		var sentB []wire.MemberNotice
		for i := 0; i < memberNoticeMaxTries+5; i++ {
			lost(a)
			dispatch(t, a)
			for _, n := range hostNotices(t, dc) {
				if n.NoticeID != first.NoticeID {
					sentB = append(sentB, n)
				}
			}
			if len(sentB) > 0 {
				break
			}
		}
		if len(sentB) != 1 || sentB[0].Generation == "" {
			t.Fatalf("new batch after old gave up = %+v, want its own send", sentB)
		}
		rows, err := a.pendingMemberNotices(ctx)
		if err != nil || len(rows) != 1 || rows[0].Member != "sOther" {
			t.Fatalf("after old batch gave up, open rows=%+v err=%v, want only new batch", rows, err)
		}
		if state, _ := a.memberQueue.stateOf("sMember"); state.Status != "gave_up" {
			t.Fatalf("old batch state = %+v, want gave_up", state)
		}
		if state, _ := a.memberQueue.stateOf("sOther"); state.Status == "gave_up" {
			t.Fatalf("new batch inherited gave_up: %+v", state)
		}
	})
	t.Run("expired batch does not poison the next batch", func(t *testing.T) {
		a, dc, first, _ := joined(t)
		a.sessions.NoteDispatch("sOther", sessionDispatch{BySession: "sLead", Goal: "K 实现", TaskID: action, TaskRole: taskRoleMember, TaskLane: "K"})
		seedTUISession(t, a, "m1", "sOther", "claude-code")
		if _, err := a.dossier.UpsertLane(ctx, ActionLane{TaskID: action, Owner: "userA", LaneKey: "K", Title: "K 实现", Status: laneStatusRunning, SessionID: "sOther", UpdatedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
		a.memberQueue.mu.Lock()
		for key, row := range a.memberQueue.rows {
			if row.Member == "sMember" {
				row.Status = "expired"
				a.memberQueue.rows[key] = row
			}
		}
		a.memberQueue.retry["sLead"] = memberNoticeRetry{tries: memberNoticeMaxTries - 1}
		a.memberQueue.mu.Unlock()
		a.handleDaemonFrame("m1", mustFrame(t, wire.TypeSessionBlocked, wire.SessionBlocked{SessionID: "sOther", Blocked: true, Tool: "approval", Source: "vendor-hook"}))
		lost(a)
		dispatch(t, a)
		got := hostNotices(t, dc)
		if len(got) != 1 || got[0].NoticeID == first.NoticeID {
			t.Fatalf("new batch after expired old = %+v, want its own send", got)
		}
		rows, err := a.pendingMemberNotices(ctx)
		if err != nil || len(rows) != 1 || rows[0].Member != "sOther" {
			t.Fatalf("open rows after expired batch=%+v err=%v", rows, err)
		}
		if state, _ := a.memberQueue.stateOf("sOther"); state.Status == "gave_up" {
			t.Fatalf("new batch inherited gave_up: %+v", state)
		}
	})
}
