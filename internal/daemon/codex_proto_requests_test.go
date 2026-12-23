//go:build !windows

package daemon

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/lumenlanai/kite/internal/convproj"
	"github.com/lumenlanai/kite/wire"
)

// 覆盖 Codex 官方协议的提问、授权及模型切换。帧取自 Codex 0.161.0 和 0.167.0
// 的录制（testdata/codex_appserver），会话记录取自同一次录制（rollout-0.167.0-ask-approval.jsonl）或
// 0.167.0 的无选项异步提问录制（testdata/codex_questions/0.167.0）。入口是生产的 AnswerConv / SelectTermMenu /
// SwitchModel；断言 codex 收到的回包与请求，终端一个字节都不写。

// codexRollout 是按行读进来的一份 codex 会话记录，feedUntil 按顺序把行喂给对话投影（与 rollout 跟读同一入口）。
type codexRollout struct {
	lines []string
	pos   int
	off   int64
}

func loadCodexRollout(t *testing.T, path ...string) *codexRollout {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(path...))
	if err != nil {
		t.Fatal(err)
	}
	return &codexRollout{lines: strings.Split(strings.TrimSpace(string(raw)), "\n")}
}

type codexRolloutRow struct {
	Type    string `json:"type"`
	Payload struct {
		Type    string          `json:"type"`
		Name    string          `json:"name"`
		CallID  string          `json:"call_id"`
		Output  string          `json:"output"`
		Content json.RawMessage `json:"content"`
	} `json:"payload"`
}

// feedUntil 喂到 stop 成立的那一行（含）为止，返回那一行；stop 为 nil 时喂完。
func (ro *codexRollout) feedUntil(t *testing.T, ps *ptySession, stop func(codexRolloutRow) bool) codexRolloutRow {
	t.Helper()
	for ro.pos < len(ro.lines) {
		data := ro.lines[ro.pos]
		ro.pos++
		var row codexRolloutRow
		if err := json.Unmarshal([]byte(data), &row); err != nil {
			t.Fatal(err)
		}
		end := ro.off + int64(len(data)) + 1
		ps.convProj.FeedBatchNoDefer([]convproj.Line{{Data: []byte(data), Off: ro.off, End: end}}, time.Now().UnixMilli())
		ro.off = end
		if stop != nil && stop(row) {
			ps.syncConvWaiting()
			return row
		}
	}
	ps.syncConvWaiting()
	if stop != nil {
		t.Fatal("会话记录里没有要等的那一行")
	}
	return codexRolloutRow{}
}

func codexCall(name string) func(codexRolloutRow) bool {
	return func(r codexRolloutRow) bool { return r.Payload.Type == "function_call" && r.Payload.Name == name }
}

func codexCallOutput(call string) func(codexRolloutRow) bool {
	return func(r codexRolloutRow) bool {
		return r.Payload.Type == "function_call_output" && r.Payload.CallID == call
	}
}

// withCodexProjection 给回放会话接上对话投影（生产里起会话时就有）。
func withCodexProjection(r *codexProtoTestRig) {
	r.ps.convProj = convproj.New(convproj.Options{SessionID: r.ps.sessionID, Vendor: convproj.VendorCodex, Version: "0.167.0", Epoch: "proto"})
}

func (r *codexProtoTestRig) frameOf(t *testing.T, typ wire.Type, out any, match func() bool) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case f := <-r.frames:
			if f.Type == typ && f.Decode(out) == nil && match() {
				return
			}
		case <-deadline:
			t.Fatalf("没等到 %s", typ)
		}
	}
}

func (r *codexProtoTestRig) answerConv(t *testing.T, cmd wire.ConvAnswer) wire.ConvAnswerResult {
	t.Helper()
	cmd.SessionID = r.ps.sessionID
	go r.sup.AnswerConv(cmd)
	var res wire.ConvAnswerResult
	r.frameOf(t, wire.TypeConvAnswerResult, &res, func() bool { return res.RequestID == cmd.RequestID })
	return res
}

func (r *codexProtoTestRig) selectMenu(t *testing.T, menuID string, index int, request string) wire.TermMenuResult {
	t.Helper()
	go r.sup.SelectTermMenu(wire.TermMenuSelect{SessionID: r.ps.sessionID, MenuID: menuID, OptionIndex: index, RequestID: request})
	var res wire.TermMenuResult
	r.frameOf(t, wire.TypeTermMenuResult, &res, func() bool { return res.RequestID == request })
	return res
}

func (r *codexProtoTestRig) questionItem(menuID string) (wire.ConvItem, bool) {
	return r.ps.convProj.QuestionItem(menuID)
}

func jsonEqual(t *testing.T, got any, wantJSON string) bool {
	t.Helper()
	var want any
	if err := json.Unmarshal([]byte(wantJSON), &want); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(got)
	var norm any
	_ = json.Unmarshal(raw, &norm)
	return reflect.DeepEqual(norm, want)
}

// 同步提问（item/tool/requestUserInput）：协议请求开出能答的提问卡，网页作答原样回包给 codex（形态与终端面板
// 交出的一致，取录制里那次网页作答落进记录的原文对比），终端不写一个字节；记录里有了结果、请求收起后卡结案，
// 同一对话随后照常空闲直发。请求已在终端答掉（serverRequest/resolved 先到）时卡转为「终端里已答」，网页再答被拒、
// 不回包，也不回 native_gone（那会让 relay 把答案再当一条消息发进去）。
func TestCodexQuestionAnsweredFromWebCard(t *testing.T) {
	r := newCodexProtoRig(t, "0.167.0")
	withCodexProjection(r)
	ro := loadCodexRollout(t, "testdata", "codex_appserver", "rollout-0.167.0-ask-approval.jsonl")
	ro.feedUntil(t, r.ps, codexCall("request_user_input"))
	const turn, call = "01a1cf2e-d45f-7601-ab8e-e51ba5c08e1f", "call_resp_yn_1"
	r.busyTurn(t, turn)
	id := r.srv.push("request.userInput", map[string]string{"TURN": turn, "ITEM": call})
	r.srv.push("status.waitingOnUserInput", nil)
	menuID := convproj.QuestionMenuID(convBoundID(call))
	eventually(t, "提问卡可答", func() bool {
		it, ok := r.questionItem(menuID)
		return ok && it.State == wire.ConvWaitOpen && it.Phase == "" && len(it.Questions) == 1 && len(it.Questions[0].Options) == 2
	})

	res := r.answerConv(t, wire.ConvAnswer{WaitID: menuID, RequestID: "web-ask-1", Answers: []wire.ConvAnswerPick{{Picks: []int{0}, Text: "网页备注"}}})
	if res.Result != wire.ConvAnswerApplied {
		t.Fatalf("网页作答应交给 codex：%+v", res)
	}
	out := ro.feedUntil(t, r.ps, codexCallOutput(call)) // 录制里这次网页作答落进记录的原文
	if resp := r.srv.waitResponse(id); !jsonEqual(t, resp["result"], out.Payload.Output) {
		t.Fatalf("回包 %v，记录里是 %s", resp["result"], out.Payload.Output)
	}
	if w := r.termWrites(); w != "" {
		t.Fatalf("作答不按键，终端却写了 %q", w)
	}

	r.srv.resolve(id)
	r.srv.push("status.active", nil)
	ro.feedUntil(t, r.ps, func(row codexRolloutRow) bool { return row.Payload.Type == "task_complete" })
	r.srv.endTurn(turn, "completed")
	r.waitState(t, "轮末变闲", r.idlePred)
	eventually(t, "卡结案、对话不再等作答", func() bool {
		it, _ := r.questionItem(menuID)
		r.ps.convMu.Lock()
		gone := r.ps.ask == nil
		r.ps.convMu.Unlock()
		return it.State == wire.ConvWaitAnswered && gone && !r.ps.awaitingInput()
	})
	r.srv.answerTurnStart("turn-after-ask")
	if got := r.deliver(wire.TermDeliver{DeliveryID: "dlv-after-ask", Text: "答完之后的一条", Source: "web", Generation: "g-ask"}); got.Outcome != wire.DeliverDelivered {
		t.Fatalf("答完后同一对话应照常直发：%+v", got)
	}

	// 终端先答：请求收起后网页再答，不回包、不按键、不转成消息。
	t.Run("answered in terminal first", func(t *testing.T) {
		r := newCodexProtoRig(t, "0.167.0")
		withCodexProjection(r)
		loadCodexRollout(t, "testdata", "codex_appserver", "rollout-0.167.0-ask-approval.jsonl").feedUntil(t, r.ps, codexCall("request_user_input"))
		r.busyTurn(t, turn)
		id := r.srv.push("request.userInput", map[string]string{"TURN": turn, "ITEM": call})
		r.srv.push("status.waitingOnUserInput", nil)
		eventually(t, "提问卡可答", func() bool { it, ok := r.questionItem(menuID); return ok && it.Phase == "" })
		r.srv.resolve(id)
		eventually(t, "卡转为终端里已答", func() bool { it, _ := r.questionItem(menuID); return it.Phase == wire.ConvPhaseLeft })
		res := r.answerConv(t, wire.ConvAnswer{WaitID: menuID, RequestID: "web-ask-late", Answers: []wire.ConvAnswerPick{{Picks: []int{1}}}})
		if res.Result != wire.ConvAnswerFailed || res.Reason != wire.ConvReasonUnsupported {
			t.Fatalf("请求已收起时网页作答应被拒（不转消息）：%+v", res)
		}
		time.Sleep(50 * time.Millisecond)
		if resp := r.srv.response(id); resp != nil || r.termWrites() != "" {
			t.Fatalf("请求收起后不该再回包或按键：%v %q", resp, r.termWrites())
		}
	})
}

// 异步提问不带选项（options=null，0.167.0 录制）：网页上写的字经 turn/steer 并进当前这一轮，消息与终端面板
// 作答写进记录的那条逐字一致；记录到了卡结案，没有 question_changed，也不转成消息。这一轮已结束时回 native_gone。
func TestCodexAsyncQuestionWithoutOptionsSteersIntoTurn(t *testing.T) {
	r := newCodexProtoRig(t, "0.167.0")
	withCodexProjection(r)
	r.srv.handle("turn/steer", func(q *codexReplayReq) {
		q.reply("turn/steer.result", map[string]string{"TURN": q.str("expectedTurnId")})
	})
	ro := loadCodexRollout(t, "testdata", "codex_questions", "0.167.0", "async-question-0.167.jsonl")
	ro.feedUntil(t, r.ps, codexCall("request_user_input_async"))
	const turn = "01a1cb0f-369a-7302-bfb1-2df94b82470c"
	r.busyTurn(t, turn)
	menuID := "q:call_xb_no_options"
	item, ok := r.questionItem(menuID)
	if !ok || !item.WaitQueued || len(item.Questions) != 1 || len(item.Questions[0].Options) != 0 || !item.Questions[0].Free {
		t.Fatalf("无选项异步提问卡：%+v", item)
	}

	res := r.answerConv(t, wire.ConvAnswer{WaitID: menuID, RequestID: "web-async-1", Answers: []wire.ConvAnswerPick{{Text: "Check the recorded question fixture first."}}})
	if res.Result != wire.ConvAnswerApplied {
		t.Fatalf("应并进当前一轮：%+v", res)
	}
	steers := r.srv.waitCalls("turn/steer", 1)
	reply := ro.feedUntil(t, r.ps, func(row codexRolloutRow) bool {
		return row.Payload.Type == "message" && strings.Contains(string(row.Payload.Content), "send_user_message_question_reply")
	})
	var content []struct {
		Text string `json:"text"`
	}
	_ = json.Unmarshal(reply.Payload.Content, &content)
	if len(steers) != 1 || steers[0].Params["expectedTurnId"] != turn || len(content) != 1 || codexInputText(t, steers[0]) != content[0].Text {
		t.Fatalf("turn/steer 应恰好一次、带当前轮、正文与记录一致：%+v 记录=%+v", steers, content)
	}
	if n := len(r.srv.callsOf("turn/start")) + len(r.srv.callsOf("thread/queue/add")); n != 0 || r.termWrites() != "" {
		t.Fatalf("作答不另起一轮、不进排队、不按键：%d %q", n, r.termWrites())
	}
	ro.feedUntil(t, r.ps, nil)
	eventually(t, "记录到了卡结案", func() bool {
		it, _ := r.questionItem(menuID)
		return it.State != wire.ConvWaitOpen
	})

	t.Run("turn already ended", func(t *testing.T) {
		r := newCodexProtoRig(t, "0.167.0")
		withCodexProjection(r)
		loadCodexRollout(t, "testdata", "codex_questions", "0.167.0", "async-question-0.167.jsonl").feedUntil(t, r.ps, codexCall("request_user_input_async"))
		res := r.answerConv(t, wire.ConvAnswer{WaitID: menuID, RequestID: "web-async-idle", Answers: []wire.ConvAnswerPick{{Text: "later"}}})
		if res.Result != wire.ConvAnswerFailed || res.Reason != wire.ConvReasonNativeGone || len(r.srv.callsOf("turn/steer")) != 0 {
			t.Fatalf("没有在跑的一轮时回 native_gone、不 steer：%+v", res)
		}
	})
}

// 授权（命令执行、MCP 工具授权表单）：协议请求开出「等你确认」卡，选项与终端里显示的一致；点「允许」「拒绝」
// 各回对应的决定，终端不写一个字节；请求收起后卡跟着收起。两个支持版本的录制各跑一遍命令授权。
func TestCodexApprovalCardWritesDecisionBack(t *testing.T) {
	// C3：共享卡面投影必须由已有录制经生产转换产生；Web 用同一份投影逐项验释义。
	t.Run("shared approval options", func(t *testing.T) {
		raw, err := os.ReadFile(filepath.Join("testdata", "codex_appserver", "approval-options.json"))
		if err != nil {
			t.Fatal(err)
		}
		var cases []struct {
			Name, Frame, Method, File string
			Decisions                 []json.RawMessage
			Options                   []string
		}
		if err := json.Unmarshal(raw, &cases); err != nil {
			t.Fatal(err)
		}
		for _, tc := range cases {
			for _, version := range codexReplayVersions() {
				var request struct {
					Method string
					Params map[string]any
				}
				raw := loadCodexReplayFrames(t, version)[tc.Frame]
				if tc.File != "" {
					raw, err = os.ReadFile(filepath.Join("testdata", "codex_appserver", tc.File))
					if err != nil {
						t.Fatal(err)
					}
				}
				if err := json.Unmarshal(raw, &request); err != nil {
					t.Fatal(err)
				}
				if tc.Method != "" {
					request.Method = tc.Method
				}
				if tc.Decisions != nil {
					request.Params["availableDecisions"] = tc.Decisions
				}
				params, _ := json.Marshal(request.Params)
				card, ok := codexApprovalCard(request.Method, params)
				var labels []string
				for _, option := range card.options {
					labels = append(labels, option.Label)
				}
				if !ok || !reflect.DeepEqual(labels, tc.Options) {
					t.Fatalf("%s/%s: got %v want %v", tc.Name, version, labels, tc.Options)
				}
			}
		}
	})

	waitCard := func(t *testing.T, r *codexProtoTestRig, menuID string) {
		t.Helper()
		eventually(t, "授权卡开出", func() bool {
			r.ps.convMu.Lock()
			defer r.ps.convMu.Unlock()
			return r.ps.convWaitID == menuID
		})
	}
	for _, version := range codexReplayVersions() {
		for _, tc := range []struct {
			name     string
			index    int
			decision string
		}{{"allow", 0, `"accept"`}, {"deny", 2, `"cancel"`}} {
			t.Run(version+"/"+tc.name, func(t *testing.T) {
				ensureCodexReplayVersion(t, version)
				r := newCodexProtoRig(t, version)
				withCodexProjection(r)
				ro := loadCodexRollout(t, "testdata", "codex_appserver", "rollout-0.167.0-ask-approval.jsonl")
				ro.feedUntil(t, r.ps, codexCall("exec_command"))
				r.busyTurn(t, "turn-appr")
				id := r.srv.push("request.commandApproval", map[string]string{"TURN": "turn-appr"})
				r.srv.push("status.waitingOnApproval", nil)
				menuID := codexApprovalMenuPrefix + "1"
				waitCard(t, r, menuID)
				a, ok := r.cs.pendingApproval()
				labels := []string{}
				for _, o := range a.options {
					labels = append(labels, o.Label)
				}
				want := []string{"Yes, proceed", "Yes, and don't ask again for commands that start with `sleep 1`", "No, and tell Codex what to do differently"}
				if !ok || a.detail != "sleep 1; echo yn-cmd-1" || !reflect.DeepEqual(labels, want) {
					t.Fatalf("卡面应与终端一致：%+v %v", a, labels)
				}
				if res := r.selectMenu(t, menuID, tc.index, "pick-"+tc.name); res.Result != wire.TermMenuApplied {
					t.Fatalf("点选应交给 codex：%+v", res)
				}
				resp := r.srv.waitResponse(id)
				if !jsonEqual(t, resp["result"], `{"decision":`+tc.decision+`}`) || r.termWrites() != "" {
					t.Fatalf("回包 %v（终端写了 %q）", resp["result"], r.termWrites())
				}
				// 同一张卡再点一次：请求已经答过，不回第二个包。
				if res := r.selectMenu(t, menuID, 0, "pick-again"); res.Result == wire.TermMenuApplied {
					t.Fatalf("同一请求不该回两次：%+v", res)
				}
				r.srv.resolve(id)
				eventually(t, "请求收起后卡收起", func() bool {
					r.ps.convMu.Lock()
					defer r.ps.convMu.Unlock()
					return r.ps.convWaitID == ""
				})
			})
		}
	}

	// MCP 工具授权表单（单选字段的 mcpServer/elicitation/request；按 0.166.0 导出的协议结构构造）。
	t.Run("tool form", func(t *testing.T) {
		r := newCodexProtoRig(t, "0.167.0")
		withCodexProjection(r)
		loadCodexRollout(t, "testdata", "codex_appserver", "rollout-0.167.0-ask-approval.jsonl").feedUntil(t, r.ps, codexCall("exec_command"))
		r.busyTurn(t, "turn-form")
		raw, err := os.ReadFile(filepath.Join("testdata", "conv", "codex", "tool-field", "protocol-request.json"))
		if err != nil {
			t.Fatal(err)
		}
		var msg map[string]any
		if err := json.Unmarshal(raw, &msg); err != nil {
			t.Fatal(err)
		}
		params := msg["params"].(map[string]any)
		params["threadId"], params["turnId"] = r.srv.thread, "turn-form"
		r.srv.mu.Lock()
		r.srv.serverID++
		id := r.srv.serverID
		r.srv.mu.Unlock()
		msg["id"] = id
		r.srv.write(msg)
		menuID := codexApprovalMenuPrefix + "1"
		waitCard(t, r, menuID)
		a, _ := r.cs.pendingApproval()
		var labels []string
		for _, o := range a.options {
			labels = append(labels, o.Label)
		}
		if !reflect.DeepEqual(labels, []string{"Allow", "Allow for this session", "Always allow", "Cancel"}) || !strings.Contains(a.prompt, "origin: https://example.com") {
			t.Fatalf("表单卡：%q %v", a.prompt, labels)
		}
		if res := r.selectMenu(t, menuID, 1, "form-session"); res.Result != wire.TermMenuApplied {
			t.Fatalf("点选应交给 codex：%+v", res)
		}
		if resp := r.srv.waitResponse(id); !jsonEqual(t, resp["result"], `{"action":"accept","content":{"permission":"allow_session"}}`) {
			t.Fatalf("表单回包：%v", resp["result"])
		}
	})
}

// checkCodexPermissionReadback 回放录制帧核对权限读回：归档用启动时的名字、没录过的值算跟不上、
// 没提到时沿用、untrusted（录到的续接响应）是 custom。
func checkCodexPermissionReadback(t *testing.T, version string) {
	r := newCodexProtoRig(t, version)
	drained := make(chan struct{})
	r.cs.effect(func() { close(drained) })
	<-drained
	r.sup.mu.Lock()
	meta := r.sup.sessMeta[r.ps.sessionID]
	meta.permissionMode = wire.PermissionModeAttended
	r.sup.sessMeta[r.ps.sessionID] = meta
	r.sup.mu.Unlock()
	r.sup.prepareRuntimeOptions(r.ps.sessionID, meta, false, true)
	expect := func(live string, tracked bool) {
		t.Helper()
		timeout := time.After(10 * time.Second)
		for {
			select {
			case f := <-r.frames:
				var ev wire.SessionRuntimeOptions
				if f.Type != wire.TypeSessionRuntimeOptions || f.Decode(&ev) != nil {
					continue
				}
				if ev.Options.PermissionTracked == nil || *ev.Options.PermissionTracked != tracked || ev.Options.PermissionLive != live {
					t.Fatalf("读回 = %q %v，应为 %q %v", ev.Options.PermissionLive, ev.Options.PermissionTracked, live, tracked)
				}
				return
			case <-timeout:
				t.Fatalf("没有等到读回 %q %v", live, tracked)
			}
		}
	}
	const name = "thread/settings/updated"
	recorded := r.srv.frames[name]
	push := func(change func(settings map[string]any)) {
		var frame map[string]any
		if err := json.Unmarshal(recorded, &frame); err != nil {
			t.Fatal(err)
		}
		change(frame["params"].(map[string]any)["threadSettings"].(map[string]any))
		raw, err := json.Marshal(frame)
		if err != nil {
			t.Fatal(err)
		}
		r.srv.frames[name] = raw
		r.srv.push(name, nil)
	}
	sandbox := func(kind string) func(map[string]any) {
		return func(s map[string]any) { s["sandboxPolicy"] = map[string]any{"type": kind} }
	}
	push(func(map[string]any) {})
	expect("attended", true)
	push(sandbox("dangerFullAccess"))
	expect("", false)
	push(sandbox("readOnly"))
	expect("readOnly", true)
	push(func(s map[string]any) {
		delete(s, "approvalPolicy")
		delete(s, "approvalsReviewer")
		delete(s, "sandboxPolicy")
	})
	r.srv.dropConn()
	expect("custom", true)
}

// 切模型与思考深度：thread/settings/update 一次，结论按 codex 广播回来的设置；不打 /model、不按键。
// 换成后 app-server 重起续接线程时带上新设置（之后的轮用新模型）；读回不是要的那个就是没换成，等不到读回是未确认。
func TestCodexSwitchModelReadsBackSettings(t *testing.T) {
	for _, version := range codexReplayVersions() {
		t.Run(version, func(t *testing.T) {
			ensureCodexReplayVersion(t, version)
			checkCodexPermissionReadback(t, version)
			r := newCodexProtoRig(t, version)
			r.srv.handle("thread/settings/update", func(q *codexReplayReq) {
				q.reply("thread/settings/update.result", nil)
				r.srv.push("thread/settings/updated", nil) // 录制：换成 gpt-6.1-sol-c / low
			})
			res := r.sup.SwitchModel(wire.SessionSwitchModel{SessionID: r.ps.sessionID, RequestID: "sw-1", Model: "gpt-6.1-sol-c", Effort: "low"})
			if res.Outcome != wire.SwitchOutcomeApplied || res.Model != "gpt-6.1-sol-c" || res.Effort != "low" {
				t.Fatalf("切换结论应按读回：%+v", res)
			}
			calls := r.srv.callsOf("thread/settings/update")
			if len(calls) != 1 || calls[0].Params["threadId"] != r.srv.thread || calls[0].Params["model"] != "gpt-6.1-sol-c" || calls[0].Params["effort"] != "low" || r.termWrites() != "" {
				t.Fatalf("应恰好一次 thread/settings/update、不按键：%+v %q", calls, r.termWrites())
			}
			if again := r.sup.SwitchModel(wire.SessionSwitchModel{SessionID: r.ps.sessionID, RequestID: "sw-1", Model: "gpt-6.1-sol-c", Effort: "low"}); again.Outcome != res.Outcome || len(r.srv.callsOf("thread/settings/update")) != 1 {
				t.Fatalf("同一请求重发应原样回报、不再发：%+v", again)
			}
			r.sup.modelKeys, r.sup.modelCatalog = func() bool { return true }, func(string) []wire.ModelOption {
				return []wire.ModelOption{{Key: "openai/gpt-6.1-sol-c", Provider: "openai", Model: "gpt-6.1-sol-c", Native: "gpt-6.1-sol-c"}}
			}
			if keyed := r.sup.SwitchModel(wire.SessionSwitchModel{SessionID: r.ps.sessionID, RequestID: "sw-key", Model: "openai/gpt-6.1-sol-c", Effort: "low"}); keyed.Outcome != wire.SwitchOutcomeApplied || keyed.Model != "openai/gpt-6.1-sol-c" {
				t.Fatalf("规范键换模型的回执应是键：%+v", keyed)
			}
			if calls := r.srv.callsOf("thread/settings/update"); len(calls) != 2 || calls[1].Params["model"] != "gpt-6.1-sol-c" {
				t.Fatalf("协议请求应收到原生值：%+v", calls)
			}
			if bad := r.sup.SwitchModel(wire.SessionSwitchModel{SessionID: r.ps.sessionID, RequestID: "sw-bad", Model: "openai/missing"}); bad.Outcome != wire.SwitchOutcomeNotApplied || bad.Reason != wire.SwitchReasonModelNotListed || len(r.srv.callsOf("thread/settings/update")) != 2 {
				t.Fatalf("目录里没有的键应拒绝且不发协议请求：%+v", bad)
			}
			r.sup.modelKeys, r.sup.modelCatalog = nil, nil
			r.srv.dropConn()
			resumes := r.srv.waitCalls("thread/resume", 1)
			cfg, _ := resumes[0].Params["config"].(map[string]any)
			if resumes[0].Params["model"] != "gpt-6.1-sol-c" || cfg["model_reasoning_effort"] != "low" {
				t.Fatalf("重起续接应带上换过的设置：%+v", resumes[0].Params)
			}

			r.waitState(t, "接回线程", func() bool { return r.cs.restarts == 0 && r.cs.rpcLocked() != nil })
			if res := r.sup.SwitchModel(wire.SessionSwitchModel{SessionID: r.ps.sessionID, RequestID: "sw-2", Model: "gpt-6-luna"}); res.Outcome != wire.SwitchOutcomeNotApplied {
				t.Fatalf("读回不是要的模型应判没换成：%+v", res)
			}
			prev := codexSwitchWait
			codexSwitchWait = 100 * time.Millisecond
			defer func() { codexSwitchWait = prev }()
			r.srv.handle("thread/settings/update", func(q *codexReplayReq) { q.reply("thread/settings/update.result", nil) })
			if res := r.sup.SwitchModel(wire.SessionSwitchModel{SessionID: r.ps.sessionID, RequestID: "sw-3", Model: "gpt-6.1-sol-c"}); res.Outcome != wire.SwitchOutcomeUnconfirmed {
				t.Fatalf("等不到读回应是未确认：%+v", res)
			}
		})
	}
}
