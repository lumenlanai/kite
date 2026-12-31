package relay

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/internal/convproj"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

func TestNativeAuthorizationMenuVisibleWhileAsyncQuestionQueued(t *testing.T) {
	a, _, _ := queuedAnswerRig(t, true)
	menu := wire.TermMenu{SessionID: "s-q", MenuID: "field-menu", Prompt: "Allow download from example?", Options: []wire.TermMenuOption{{Index: 0, Label: "Allow"}, {Index: 1, Label: "Allow for this session"}, {Index: 2, Label: "Always allow"}, {Index: 3, Label: "Cancel"}}}
	a.noteSessionMenu(menu)
	s, _ := a.sessions.Get("s-q")
	view := a.sessionToolViewOf(s, a.sessionPendingIndexFor("userA"))
	if view.Waiting == nil || view.Waiting.Reason != "menu" || view.Waiting.Menu == nil || len(view.Waiting.Menu.Options) != 4 || view.Waiting.Menu.Prompt != menu.Prompt {
		t.Fatalf("queued question hid native authorization: %+v", view.Waiting)
	}
	a.noteSessionMenu(wire.TermMenu{SessionID: "s-q"})
	view = a.sessionToolViewOf(s, a.sessionPendingIndexFor("userA"))
	if view.Waiting == nil || view.Waiting.Reason != "question" {
		t.Fatalf("queued question lost after menu cleared: %+v", view.Waiting)
	}
	// 没有可点项的菜单是只收用户本人点选的确认框：智能体看得到、答被拒，用户在卡上点照常下发。
	a, dc, _ := queuedAnswerRig(t, true)
	a.noteSessionMenu(wire.TermMenu{SessionID: "s-q", MenuID: "confirm", Prompt: "mcp__demo__delete\nslug: \"" + strings.Repeat("字", 600) + "\"", Options: []wire.TermMenuOption{}})
	_, _, err := a.executeSessionControl(context.Background(), "userA", sessiontools.Menu, sessionToolArgs{SessionID: "s-q", MenuID: "confirm", OptionIndex: new(int)})
	if err == nil || err.Error() != "user_confirmation_required" || mcpErrorText(err) == err.Error() {
		t.Fatalf("agent answer: %v", err)
	}
	click, _ := wire.NewFrame(wire.TypeTermMenuSelect, wire.TermMenuSelect{SessionID: "s-q", MenuID: "conv:1:card", OptionIndex: 1})
	cmd := wire.TermMenuSelect{SessionID: "s-q", MenuID: "conv:1:card", OptionIndex: 1}
	for _, origin := range []*wsConn{nil, {delegated: true}, {}} { // 只有本人的网页连接放行
		a.handleWebCommandCtx("userA", "", "", origin, click)
	}
	if code := (hostRuntime{a: a}).SelectTermMenuAs("userA", cmd); code != "user_confirmation_required" {
		t.Fatalf("extension entry: %q", code)
	}
	asked, _ := a.sessions.Get("s-q")
	a.noteLoopSessionWaiting(asked, "operator")
	events, _ := a.agentEvents.ListAgentEvents(context.Background(), "userA", 0, 200)
	prompts := 0
	for _, e := range events {
		var d struct{ Prompt string }
		if _ = json.Unmarshal(e.Payload, &d); e.Kind == sessiontools.EventSessionWaiting && d.Prompt != "" {
			if prompts++; len([]rune(d.Prompt)) > 501 {
				t.Fatalf("event carries the whole prompt: %d", len([]rune(d.Prompt)))
			}
		}
	}
	if prompts < 2 {
		t.Fatalf("waiting events: %d", prompts)
	}
	// 菜单帧少了第 3 项（切到自动档）：带着的项委托票照旧，缺的那一项拿对话卡编号也点不到。
	dc.menuApprovalCap = true // 电脑端会打审批标记时，没打标记的菜单就是普通菜单
	a.noteSessionMenu(wire.TermMenu{SessionID: "s-q", MenuID: "numbered", ConvMenuID: "conv:1:card", Options: []wire.TermMenuOption{{Label: "Yes"}, {Index: 1, Label: "Yes, and"}, {Index: 3, Label: "No"}}})
	a.handleWebCommandCtx("userA", "", "", &wsConn{delegated: true}, click)
	cmd.OptionIndex = 2
	hidden, _ := wire.NewFrame(wire.TypeTermMenuSelect, cmd)
	for _, origin := range []*wsConn{nil, {delegated: true}, {}} {
		a.handleWebCommandCtx("userA", "", "", origin, hidden)
	}
	if code := (hostRuntime{a: a}).SelectTermMenuAs("userA", cmd); code != "user_confirmation_required" {
		t.Fatalf("extension entry, hidden option: %q", code)
	}
	var selected []wire.TermMenuSelect
	for _, f := range collectDaemonFrames(dc) {
		var got wire.TermMenuSelect
		if f.Type == wire.TypeTermMenuSelect && f.Decode(&got) == nil {
			selected = append(selected, got)
		}
	}
	if len(selected) != 3 || selected[2].OptionIndex != 2 || selected[0].MenuID != "conv:1:card" {
		t.Fatalf("only the user's click may reach the computer: %+v", selected)
	}
	// 由授权钩子作答的卡：没有菜单帧、帧编号不同或帧里没有可点项时，只有本人点得动。
	const hookID = wire.ConvPermissionMenuPrefix + "0123456789abcdef0123456789abcdef"
	cmd = wire.TermMenuSelect{SessionID: "s-q", MenuID: hookID}
	click, _ = wire.NewFrame(wire.TypeTermMenuSelect, cmd)
	for name, frame := range map[string]wire.TermMenu{
		"no frame":   {SessionID: "s-q"},
		"other card": {SessionID: "s-q", MenuID: wire.ConvPermissionMenuPrefix + "other", Options: []wire.TermMenuOption{{Label: "Yes"}}},
		"no options": {SessionID: "s-q", MenuID: hookID, Options: []wire.TermMenuOption{}},
	} {
		a.noteSessionMenu(frame)
		for _, origin := range []*wsConn{nil, {delegated: true}, {}} {
			a.handleWebCommandCtx("userA", "", "", origin, click)
		}
		if code := (hostRuntime{a: a}).SelectTermMenuAs("userA", cmd); code != "user_confirmation_required" {
			t.Fatalf("extension entry, %s: %q", name, code)
		}
		reached := 0
		for _, f := range collectDaemonFrames(dc) {
			if f.Type == wire.TypeTermMenuSelect {
				reached++
			}
		}
		if reached != 1 {
			t.Fatalf("%s: %d clicks reached the computer", name, reached)
		}
	}
}

// menuGateAuth：按票给身份。phone* 是手机应用里的本人，agent 是别的委托方。
type menuGateAuth struct{ stubWebAuthn }

func (menuGateAuth) VerifyIdentity(_ context.Context, token string) (Identity, error) {
	// 权限名照真实委托票的写法写死，不取被测常量。
	id := Identity{Actor: "userA", Kind: ext.CredentialDelegated, SessionKey: token, Scopes: []string{"kite:ws.connect", "kite:approvals.read"}}
	switch token {
	case "web":
		return Identity{Actor: "userA", Kind: credentialWeb}, nil
	case "phone":
		id.Scopes = append(id.Scopes, "kite:sessions.write")
		return id, nil
	case "phone-readonly", "agent":
		return id, nil
	}
	return Identity{}, ErrWebTokenInvalid
}

// fakeConfirm 是验票实现的假对端：只认它发出过的票，且动作、对象、摘要、本人都得对上。
type fakeConfirm struct {
	mu            sync.Mutex
	issued        map[string]fakeTicket
	off, unusable bool
}

type fakeTicket struct {
	actor string
	op    ext.ConfirmOp
}

func (f *fakeConfirm) issue(actor, action, resource string, digest [32]byte) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.issued == nil {
		f.issued = map[string]fakeTicket{}
	}
	token := fmt.Sprintf("ticket-%d-%d", time.Now().UnixNano(), len(f.issued))
	f.issued[token] = fakeTicket{actor: actor, op: ext.ConfirmOp{Action: action, Resource: resource, Digest: digest}}
	return token
}

func (f *fakeConfirm) DeviceConfirmReady() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return !f.off
}

func (f *fakeConfirm) VerifyConfirm(_ context.Context, token, actor string, op ext.ConfirmOp) (ext.ConfirmTicket, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.unusable {
		return ext.ConfirmTicket{}, ext.ErrConfirmUnavailable
	}
	if got, ok := f.issued[token]; !ok || got.actor != actor || got.op != op {
		return ext.ConfirmTicket{}, ext.ErrConfirmInvalid
	}
	return ext.ConfirmTicket{JTI: token, KeyID: "key-fixture"}, nil
}

// 谁能答审批菜单：按来访连接与 MCP 两个真实入口各点一次，数实际到电脑端的帧。
func TestMenuAnswerGateByCaller(t *testing.T) {
	a := newTestApp()
	dc := seedOwnedMachine(a, "userA", "m-q", "")
	seedTUISession(t, a, "m-q", "s-q", "claude-code")
	if _, _, err := a.sessions.transitionPhase("s-q", phaseTurnStarted, "", "turn-q", nil); err != nil {
		t.Fatal(err)
	}
	a.delegatedPolicy = handoffPolicy{}
	confirms := &fakeConfirm{}
	a.deviceConfirm = confirms
	useTestWebAuthn(a, menuGateAuth{})
	router := gin.New()
	router.GET("/v1/web/connect", a.handleWebConnect)
	server := httptest.NewServer(router)
	defer server.Close()
	dial := func(token, caps string) *websocket.Conn {
		t.Helper()
		conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/v1/web/connect?token="+token+"&caps="+caps, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		return conn
	}
	web, phone, readonly := dial("web", ""), dial("phone", "device_confirm.v1"), dial("phone-readonly", "device_confirm.v1")
	oldPhone, agent := dial("phone", ""), dial("agent", "")
	sent := func() (n int) {
		for _, f := range collectDaemonFrames(dc) {
			if f.Type == wire.TypeTermMenuSelect {
				if strings.Contains(string(f.Payload), "confirm") {
					t.Errorf("ticket forwarded to the computer: %s", f.Payload)
				}
				n++
			}
		}
		return n
	}
	requests := 0
	ticket := "" // 下一次点选随带的确认票
	// click 返回原因码（放行为空）与到电脑端的帧数。
	click := func(conn *websocket.Conn, menuID string, index int, picks ...int) (string, int) {
		t.Helper()
		requests++
		id := fmt.Sprintf("click-%d", requests)
		if err := conn.WriteJSON(mustFrame(t, wire.TypeTermMenuSelect, wire.TermMenuSelect{SessionID: "s-q", MenuID: menuID, OptionIndex: index, Picks: picks, RequestID: id, Confirm: ticket})); err != nil {
			t.Fatal(err)
		}
		// 电脑端没声明会回结局时，放行的点选没有回帧；紧跟一个非法点选当分界。
		if err := conn.WriteJSON(mustFrame(t, wire.TypeTermMenuSelect, wire.TermMenuSelect{SessionID: "s-none", MenuID: "x", RequestID: id + "-end"})); err != nil {
			t.Fatal(err)
		}
		reason := ""
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		for {
			var frame wire.Frame
			if err := conn.ReadJSON(&frame); err != nil {
				t.Fatal(err)
			}
			var result wire.TermMenuResult
			if frame.Type != wire.TypeTermMenuResult || frame.Decode(&result) != nil {
				continue
			}
			if result.RequestID == id {
				reason = result.Reason
			}
			if result.RequestID == id+"-end" {
				return reason, sent()
			}
		}
	}
	denied := func() int {
		return len(a.audit.Query(AuditQuery{MachineID: "m-q", Kind: AuditSessionPrompt, Result: "denied"}))
	}
	expect := func(name string, conn *websocket.Conn, menuID string, index int, reason string) {
		t.Helper()
		before, frames := denied(), 0
		if reason == "" {
			frames = 1
		}
		got, n := click(conn, menuID, index)
		if got != reason || n != frames || denied()-before != 1-frames {
			t.Fatalf("%s: reason %q frames %d audit %d, want %q %d", name, got, n, denied()-before, reason, frames)
		}
	}
	// agentAnswer 走智能体的 MCP 工具入口。
	agentAnswer := func(menuID string, index int) (string, int) {
		t.Helper()
		_, _, err := a.executeSessionControl(context.Background(), "userA", sessiontools.Menu, sessionToolArgs{SessionID: "s-q", MenuID: menuID, OptionIndex: &index})
		if err != nil {
			return err.Error(), sent()
		}
		return "", sent()
	}
	const hookID = wire.ConvPermissionMenuPrefix + "0123456789abcdef0123456789abcdef"
	convID := "" // 帧里带的对话卡编号（电脑端算好的，对服务端是不透明的串）
	show := func(menuID, risk string, ownerOnly bool, labels ...string) {
		t.Helper()
		menu := wire.TermMenu{SessionID: "s-q", MenuID: menuID, ConvMenuID: convID, Options: []wire.TermMenuOption{}}
		for i, label := range labels {
			menu.Options = append(menu.Options, wire.TermMenuOption{Index: i, Label: label, Widens: label == "Yes, and don’t ask again"})
		}
		if risk != "" {
			deny := 1
			menu.Approval = &wire.TermApproval{Risk: risk, OwnerOnly: ownerOnly, DenyIndex: &deny}
		}
		a.handleDaemonFrame("m-q", mustFrame(t, wire.TypeTermMenu, menu))
	}
	agentCheck := func(name, menuID string, index int, reason string) {
		t.Helper()
		frames := 0
		if reason == "" {
			frames = 1
		}
		before := denied()
		if got, n := agentAnswer(menuID, index); got != reason || n != frames || reason != "" && denied()-before != 1 {
			t.Fatalf("mcp %s: %q frames %d audit %d", name, got, n, denied()-before)
		}
	}
	dc.menuApprovalCap = true

	// 高风险：网页本人照常过；应用里的本人只能拒绝；其他人一律不行。
	show(hookID, "high", true, "Yes", "No")
	agentCheck("high", hookID, 0, "user_confirmation_required")
	expect("web approves high", web, hookID, 0, "")
	expect("phone denies high", phone, hookID, 1, "")
	expect("phone approves high", phone, hookID, 0, "confirm_required")
	// 命令作答的摘要口径用固定向量钉住（与签名端同一份）。
	vector := menuAnswerDigest("sess_0001", "conv:hook:9f2c", 12)
	if got := base64.RawURLEncoding.EncodeToString(vector[:]); got != "6ancc5MX75f6VbujhwcW7VnjsZBSIpuLtoCpQp-5BrU" {
		t.Fatalf("menu answer digest = %s", got)
	}
	allow := func() string {
		return confirms.issue("userA", "menu.answer", "s-q/"+hookID, menuAnswerDigest("s-q", hookID, 0))
	}
	ticket = allow()
	expect("phone approves high with its ticket", phone, hookID, 0, "")
	if rows := a.audit.Query(AuditQuery{Kind: AuditDecisionConfirm, Result: "ok"}); len(rows) != 1 || rows[0].SessionID != "s-q" || rows[0].MachineID != "m-q" {
		t.Fatalf("menu confirm audit lost its conversation: %+v", rows)
	}
	expect("ticket for another option", phone, hookID, 5, "confirm_invalid")
	expect("read-only phone with a ticket", readonly, hookID, 0, "user_confirmation_required")
	expect("agent with a ticket", agent, hookID, 0, "user_confirmation_required")
	confirms.unusable = true
	expect("ticket cannot be checked", phone, hookID, 0, "confirm_unavailable")
	confirms.unusable = false
	ticket = ""
	expect("old phone approves high", oldPhone, hookID, 0, "execution_denied")
	expect("read-only phone denies", readonly, hookID, 1, "user_confirmation_required")
	expect("agent connection", agent, hookID, 0, "user_confirmation_required")
	if s, _ := a.sessions.Get("s-q"); !a.sessionToolViewOf(s, a.sessionPendingIndexFor("userA")).Waiting.Menu.OwnerOnly {
		t.Fatal("agent does not see ownerOnly")
	}

	// 收起但普通：智能体不能答，应用里的本人能同意。
	show(hookID, "normal", true, "Yes", "No")
	agentCheck("collapsed", hookID, 0, "user_confirmation_required")
	expect("phone approves collapsed ordinary", phone, hookID, 0, "")

	// 完整的普通框：智能体可点只同意这一次的项，扩大权限的不行。
	show("m-normal", "normal", false, "Yes", "Yes, and don’t ask again", "No")
	agentCheck("normal", "m-normal", 0, "")
	agentCheck("widens", "m-normal", 1, "user_confirmation_required")
	expect("phone widens", phone, "m-normal", 1, "")

	// 普通终端菜单的编号会重复：没列出的项没有逐笔确认这条路。
	expect("phone unlisted on terminal menu", phone, "m-normal", 7, "user_confirmation_required")
	// 普通终端菜单的编号会重复：带着对得上的票也不放行。
	ticket = confirms.issue("userA", "menu.answer", "s-q/m-normal", menuAnswerDigest("s-q", "m-normal", 7))
	expect("terminal menu with a valid ticket", phone, "m-normal", 7, "user_confirmation_required")

	// 拒绝不看风险：普通框、没有可点项也能拒绝；一次选几项不算拒绝。
	const emptyID = wire.ConvPermissionMenuPrefix + "1123456789abcdef0123456789abcdef"
	show(emptyID, "normal", false)
	ticket = allow()
	expect("ticket moved to another wait", phone, emptyID, 0, "confirm_invalid")
	ticket = ""
	expect("phone denies ordinary box without options", phone, emptyID, 1, "")
	expect("phone approves box without options", phone, emptyID, 0, "confirm_required")
	if reason, frames := click(phone, emptyID, 1, 0); reason != "confirm_required" || frames != 0 {
		t.Fatalf("picks are not a denial: %q %d", reason, frames)
	}

	// 编号对不上就不是同一框。没有帧：
	a.handleDaemonFrame("m-q", mustFrame(t, wire.TypeTermMenu, wire.TermMenu{SessionID: "s-q"}))
	expect("no frame: phone on hook card", phone, hookID, 1, "confirm_required")
	expect("no frame: agent connection", agent, hookID, 1, "user_confirmation_required")
	expect("no frame: phone on terminal menu", phone, "m-normal", 0, "user_confirmation_required")
	expect("no frame: web", web, hookID, 0, "")
	// 刚换框：点的还是旧编号，新框的项与拒绝都不借给它。
	show(emptyID, "normal", false, "Yes", "No")
	expect("swapped: phone denies old card", phone, hookID, 1, "confirm_required")
	expect("swapped: agent on old card", agent, hookID, 0, "user_confirmation_required")
	// 对话卡认帧里带的卡编号。
	convID = "conv:3:9f2a"
	show("m-normal", "normal", false, "Yes", "No")
	expect("conv card: agent", agent, "conv:3:9f2a", 0, "")
	expect("conv card: phone approves", phone, "conv:3:9f2a", 0, "")
	expect("conv card: phone denies", phone, "conv:3:9f2a", 1, "")
	expect("another card: agent", agent, "conv:3:77c1", 0, "user_confirmation_required")
	expect("another card: phone", phone, "conv:3:77c1", 1, "user_confirmation_required")
	expect("unrecognized conv card", agent, "conv:3:manual", 0, "user_confirmation_required")
	expect("unrecognized conv card: phone", phone, "conv:3:manual", 0, "user_confirmation_required")
	convID = "conv:4:5b0d"
	show("m-normal", "high", true, "Yes", "No")
	expect("high conv card: phone approves", phone, "conv:4:5b0d", 0, "user_confirmation_required")
	expect("high conv card: phone denies", phone, "conv:4:5b0d", 1, "")
	convID = ""
	show("m-normal", "normal", false, "Yes", "No")
	expect("frame without card id: phone", phone, "conv:4:5b0d", 0, "user_confirmation_required")

	// 普通提问菜单照旧。
	show("m-ask", "", false, "Red", "Blue")
	agentCheck("plain question", "m-ask", 0, "")

	// 旧电脑不打标记：两、三、四项的命令确认都不给智能体；网页与应用里的本人不变。
	dc.menuApprovalCap = false
	for _, labels := range [][]string{
		{"Yes", "No"},
		{"Yes", "Yes, allow reading from tmp/ from this project", "No"},
		{"Yes", "Yes, and don’t ask again for: env", "Yes, and switch to auto mode", "No"},
	} {
		show("m-old", "", false, labels...)
		agentCheck("old computer", "m-old", 0, "user_confirmation_required")
		expect("old computer agent connection", agent, "m-old", 0, "user_confirmation_required")
		expect("old computer web", web, "m-old", 0, "")
		expect("old computer phone", phone, "m-old", 0, "")
	}
	show("m-old", "", false, "Yes", "No")
	expect("old computer conv card: phone approves", phone, "conv:3:9f2a", 0, "")
	expect("old computer conv card: phone denies", phone, "conv:3:9f2a", 1, "")
	expect("old computer conv card: agent", agent, "conv:3:9f2a", 0, "user_confirmation_required")
	expect("old computer unrecognized card: phone", phone, "conv:3:manual", 0, "user_confirmation_required")
	expect("old computer, stale id: agent", agent, "m-gone", 0, "user_confirmation_required")
	expect("old computer, stale id: phone", phone, hookID, 0, "confirm_required")
	show("m-ask", "", false, "Red", "Blue")
	agentCheck("plain question on old computer", "m-ask", 0, "")
}

// Codex 异步提问的转消息正文与原生面板作答同形（单行、带 questionItemId）。
func TestComposeQuestionReplyCodexNativeShape(t *testing.T) {
	q := wire.TermQuestions{Questions: []wire.Question{{
		Text:    "Which color?",
		Options: []wire.QuestionOption{{Label: "Red"}, {Label: "Green"}},
	}}}
	text, shown, err := composeQuestionReply(Session{Vendor: "codex"}, q, "q:call_17cd", []wire.ConvAnswerPick{{Picks: []int{1}}})
	if err != nil {
		t.Fatalf("拼装失败：%v", err)
	}
	want := `<send_user_message_question_reply>[{"answer":"Green","question":"Which color?","questionItemId":"[\"request_user_input_async\",\"call_17cd\",0]"}]</send_user_message_question_reply>`
	if text != want {
		t.Fatalf("Codex 作答形态不对：\n got %q\nwant %q", text, want)
	}
	if strings.Contains(text, "\n") || shown != "Green" {
		t.Fatalf("必须单行且回显所选文字：%q / %q", text, shown)
	}
}

// 其它承载的转消息是给人读的正文：题面 + 所选项。
func TestComposeQuestionReplyHumanForm(t *testing.T) {
	q := wire.TermQuestions{Questions: []wire.Question{{
		Text:    "Which color?",
		Options: []wire.QuestionOption{{Label: "Red"}, {Label: "Green"}},
	}}}
	text, shown, err := composeQuestionReply(Session{Vendor: "claude-code"}, q, "q:call_1", []wire.ConvAnswerPick{{Picks: []int{1}}})
	if err != nil {
		t.Fatalf("拼装失败：%v", err)
	}
	if text != "Which color?\nGreen" || shown != "Green" {
		t.Fatalf("正文应为题面加所选项，得 %q / %q", text, shown)
	}
}

func TestMysqlQuestionCardAnswerableFollowsReply(t *testing.T) {
	pg, err := OpenMySQL(context.Background(), mysqlDSN(t), zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pg.Close() })
	ctx := context.Background()
	a, _ := waitProjectionRig(t)
	repo := NewMysqlSessionRepo(pg)
	session, _ := a.sessions.Get("s-waits")
	if err := repo.SaveSession(session); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pg.db.Exec("DELETE FROM session_deliveries WHERE session_id=?", session.ID)
		_ = repo.DeleteSession(session.ID)
	})
	a.sessions.repo = repo
	a.deliveries = newSessionDeliveryStore(pg.db)
	item := waitItem(1)
	ingestWait(t, a, 10, item)
	d, err := a.deliveries.create(ctx, sessionDelivery{Owner: "userA", Recipient: "userA", SessionID: session.ID, DeliveryID: "reply:q:call_1:1", Text: "answer", Source: wire.DeliverSourceAskReply})
	if err != nil {
		t.Fatal(err)
	}
	for _, phase := range []string{"queued", "written", "delivered"} {
		if phase != "queued" {
			d.State, d.Outcome = "done", wire.DeliverWritten
			if phase == "delivered" {
				d.Outcome = wire.DeliverDelivered
				if _, err := a.deliveries.refine(ctx, d); err != nil {
					t.Fatal(err)
				}
			} else if err := a.deliveries.update(ctx, d); err != nil {
				t.Fatal(err)
			}
			d, err = a.deliveries.lookup(ctx, d.Owner, d.SessionID, d.DeliveryID)
			if err != nil {
				t.Fatal(err)
			}
		}
		a.pushQuestionReply(d)
		b := newTestApp()
		b.sessions = NewSessionStore(200, NewMysqlSessionRepo(pg))
		b.deliveries = newSessionDeliveryStore(pg.db)
		if err := b.sessions.Hydrate(); err != nil {
			t.Fatal(err)
		}
		_, card, ok := b.persistedQuestionCard(session.ID, item.MenuID)
		if !ok || card.Answerable {
			t.Fatalf("%s after restart still answerable: %+v", phase, card)
		}
		stored, ok := b.persistedQuestionItem(session.ID, item.MenuID)
		if !ok || stored.Reply == nil || string(stored.Reply.State) != phase {
			t.Fatalf("%s reply lost: %+v", phase, stored)
		}
		pending, err := b.persistedQuestionInteractions(session.ID)
		if err != nil {
			t.Fatal(err)
		}
		want := 1
		if phase == "delivered" {
			want = 0
			if stored.State != wire.ConvWaitAnswered {
				t.Fatalf("delivered card open: %+v", stored)
			}
		}
		if len(pending) != want {
			t.Fatalf("%s pending=%+v", phase, pending)
		}
	}
}

func queuedAnswerRig(t *testing.T, forwardCap bool) (*App, *wsConn, wire.ConvAnswer) {
	t.Helper()
	a := newTestApp()
	dc := seedOwnedMachine(a, "userA", "m-q", "")
	dc.convAnswerCap = true
	dc.convAnswerForwardCap = forwardCap
	dc.termDeliverJoinCap = true
	seedTUISession(t, a, "m-q", "s-q", "codex")
	if _, _, err := a.sessions.transitionPhase("s-q", phaseTurnStarted, "", "turn-q", nil); err != nil {
		t.Fatal(err)
	}
	q := wire.TermQuestions{SessionID: "s-q", BatchID: "q:async-q", Count: 1, Mode: "queued", Complete: true,
		Card:      &wire.TermQuestionCard{WaitID: "q:async-q", Answerable: true, Queued: true},
		Questions: []wire.Question{{Text: "Which color?", Options: []wire.QuestionOption{{Label: "Red"}, {Label: "Green"}}}},
	}
	a.sessionQuestions.Store("s-q", q)
	return a, dc, wire.ConvAnswer{SessionID: "s-q", WaitID: q.Card.WaitID, RequestID: "web-answer", Answers: []wire.ConvAnswerPick{{Picks: []int{1}}}}
}

func assertQueuedAnswerInterject(t *testing.T, a *App, dc *wsConn, r wire.ConvAnswerResult) {
	t.Helper()
	if r.Result != wire.ConvAnswerForwarded || r.DeliveryID == "" {
		t.Fatalf("not forwarded: %+v", r)
	}
	rows, err := a.deliveries.replyAttempts(context.Background(), "s-q", "q:async-q")
	if err != nil || len(rows) != 1 {
		t.Fatalf("reply rows=%+v err=%v", rows, err)
	}
	if rows[0].WhenBusy != "interject" || rows[0].DeliveryID != r.DeliveryID || !strings.Contains(rows[0].Text, "Green") {
		t.Fatalf("reply not immediate/exclusive: %+v", rows[0])
	}
	var sent bool
	frames := collectDaemonFrames(dc)
	for len(frames) > 0 {
		f := frames[0]
		frames = frames[1:]
		if f.Type == wire.TypeConvAnswer {
			t.Fatal("old daemon received a native answer instead of direct message forwarding")
		}
		if f.Type != wire.TypeTermDeliver {
			continue
		}
		var d wire.TermDeliver
		if err := f.Decode(&d); err != nil {
			t.Fatal(err)
		}
		if d.Generation == "" {
			a.noteSessionDelivered("m-q", wire.TermDelivered{SessionID: d.SessionID, DeliveryID: d.DeliveryID, Outcome: wire.DeliverReady})
			frames = append(frames, collectDaemonFrames(dc)...)
			continue
		}
		if !d.Join || d.Generation != "turn-q" || d.WhenBusy != "interject" {
			t.Fatalf("did not join running turn: %+v", d)
		}
		sent = true
	}
	if !sent {
		t.Fatal("answer held behind running turn; no term.deliver")
	}
	row, err := a.deliveries.lookup(context.Background(), "userA", "s-q", r.DeliveryID)
	if err != nil {
		t.Fatal(err)
	}
	a.noteSessionDelivered("m-q", wire.TermDelivered{SessionID: row.SessionID, DeliveryID: daemonDeliveryID(row), Generation: row.Generation, Outcome: wire.DeliverDelivered})
	row, err = a.deliveries.lookup(context.Background(), "userA", "s-q", r.DeliveryID)
	if err != nil || row.Outcome != wire.DeliverDelivered {
		t.Fatalf("answer not delivered: %+v %v", row, err)
	}
}

func TestQueuedAnswerDuringRunningTurnDeliversImmediately(t *testing.T) {
	a, dc, cmd := queuedAnswerRig(t, false) // daemon knows conv.answer but lacks safe-forward capability
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	r, code := a.convAnswerAwait(ctx, "userA", cmd)
	if code != "" {
		t.Fatal(code)
	}
	assertQueuedAnswerInterject(t, a, dc, r)
}

func TestQueuedAnswerWhileOtherPanelForwardsInterject(t *testing.T) {
	a, dc, cmd := queuedAnswerRig(t, true)
	q, _, _ := a.questionCardOf(cmd.SessionID, cmd.WaitID)
	w := &convAnswerWait{actor: "userA", clientRequest: cmd.RequestID, sessionID: cmd.SessionID, machineID: "m-q", waitID: cmd.WaitID, cmd: cmd, card: q, done: make(chan wire.ConvAnswerResult, 1)}
	req := a.beginConvAnswerWait("userA", w)
	a.noteDaemonConvAnswerResult("m-q", wire.ConvAnswerResult{SessionID: cmd.SessionID, WaitID: cmd.WaitID, RequestID: req, Result: wire.ConvAnswerFailed, Reason: wire.ConvReasonNativeGone})
	select {
	case r := <-w.done:
		assertQueuedAnswerInterject(t, a, dc, r)
	case <-time.After(time.Second):
		t.Fatal("other-panel result did not forward")
	}
}

func TestDrivingTimeoutForwards(t *testing.T) {
	a, dc, cmd := queuedAnswerRig(t, true)
	q, _, _ := a.questionCardOf(cmd.SessionID, cmd.WaitID)
	w := &convAnswerWait{actor: "userA", clientRequest: cmd.RequestID, sessionID: cmd.SessionID, machineID: "m-q", waitID: cmd.WaitID, cmd: cmd, card: q, done: make(chan wire.ConvAnswerResult, 1)}
	req := a.beginConvAnswerWait("userA", w)
	if convAnswerWaitMax != 10*time.Second {
		t.Fatalf("drive wait=%s", convAnswerWaitMax)
	}
	// Run the deadline callback directly; daemon owns actual ten-second cancellation.
	a.convAnswerTimedOut(req, w)
	select {
	case r := <-w.done:
		assertQueuedAnswerInterject(t, a, dc, r)
	case <-time.After(time.Second):
		t.Fatal("driving timeout did not forward")
	}
	// A delayed native failure and repeated deadline cannot insert another reply.
	a.noteDaemonConvAnswerResult("m-q", wire.ConvAnswerResult{SessionID: cmd.SessionID, WaitID: cmd.WaitID, RequestID: req, Result: wire.ConvAnswerFailed, Reason: wire.ConvReasonNativeGone})
	a.convAnswerTimedOut(req, w)
	rows, err := a.deliveries.replyAttempts(context.Background(), cmd.SessionID, cmd.WaitID)
	if err != nil || len(rows) != 1 {
		t.Fatalf("duplicate timeout reply: %+v %v", rows, err)
	}
}

func TestAnswerConvMenuChangedNotForwarded(t *testing.T) {
	a, dc, cmd := queuedAnswerRig(t, true)
	q, _, _ := a.questionCardOf(cmd.SessionID, cmd.WaitID)
	w := &convAnswerWait{actor: "userA", clientRequest: cmd.RequestID, sessionID: cmd.SessionID, machineID: "m-q", waitID: cmd.WaitID, cmd: cmd, card: q, done: make(chan wire.ConvAnswerResult, 1)}
	request := a.beginConvAnswerWait("userA", w)
	a.noteDaemonConvAnswerResult("m-q", wire.ConvAnswerResult{SessionID: cmd.SessionID, WaitID: cmd.WaitID, RequestID: request, Result: wire.ConvAnswerFailed, Reason: "menu_changed"})
	select {
	case result := <-w.done:
		if result.Reason != "menu_changed" || result.Result == wire.ConvAnswerForwarded {
			t.Fatalf("menu change silently forwarded: %+v", result)
		}
	case <-time.After(time.Second):
		t.Fatal("menu changed result disappeared")
	}
	rows, err := a.deliveries.replyAttempts(context.Background(), cmd.SessionID, cmd.WaitID)
	if err != nil || len(rows) != 0 {
		t.Fatalf("changed menu created a reply: %+v %v", rows, err)
	}
	for _, frame := range collectDaemonFrames(dc) {
		if frame.Type == wire.TypeTermDeliver {
			t.Fatal("changed menu wrote a message")
		}
	}
}

func TestForwardAttemptRules(t *testing.T) {
	a, _, cmd := queuedAnswerRig(t, false)
	session, _ := a.sessions.Get(cmd.SessionID)
	question, _, _ := a.questionCardOf(cmd.SessionID, cmd.WaitID)
	ctx := context.Background()
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(pick int) {
			defer wg.Done()
			<-start
			_, _ = a.forwardQuestionAnswer(ctx, "userA", session, question, cmd.WaitID, []wire.ConvAnswerPick{{Picks: []int{pick}}}, "", "test")
		}(i)
	}
	close(start)
	wg.Wait()
	rows, err := a.deliveries.replyAttempts(ctx, session.ID, cmd.WaitID)
	if err != nil || len(rows) != 1 {
		t.Fatalf("concurrent forward created %d rows: %v", len(rows), err)
	}
	first := rows[0]
	if _, err := a.forwardQuestionAnswer(ctx, "userA", session, question, cmd.WaitID, cmd.Answers, "", "test"); err == nil {
		t.Fatal("inflight reply was answerable twice")
	}
	first.State, first.Outcome, first.Reason = "failed", wire.DeliverFailed, "fixture_failed"
	if err := a.deliveries.update(ctx, first); err != nil {
		t.Fatal(err)
	}
	a.pushQuestionReply(first)
	next, err := a.forwardQuestionAnswer(ctx, "userA", session, question, cmd.WaitID, cmd.Answers, first.DeliveryID, "test")
	if err != nil || next == nil || next.Attempt != 2 {
		t.Fatalf("failed reply cannot be replaced: %+v %v", next, err)
	}
	rows, err = a.deliveries.replyAttempts(ctx, session.ID, cmd.WaitID)
	if err != nil || len(rows) != 2 {
		t.Fatalf("replacement rows=%+v err=%v", rows, err)
	}
	var current sessionDelivery
	for _, row := range rows {
		if row.DeliveryID == next.DeliveryID {
			current = row
		}
	}
	current.State, current.Outcome = "done", wire.DeliverDelivered
	if err := a.deliveries.update(ctx, current); err != nil {
		t.Fatal(err)
	}
	a.pushQuestionReply(current)
	if _, err := a.forwardQuestionAnswer(ctx, "userA", session, question, cmd.WaitID, cmd.Answers, current.DeliveryID, "test"); err == nil {
		t.Fatal("delivered answer accepted another replacement")
	}
}

func TestForwardAttemptExclusiveAfterConcurrentClaim(t *testing.T) {
	testForwardAttemptExclusiveAfterConcurrentClaim(t, nil)
}

func TestMysqlForwardAttemptExclusiveAfterConcurrentClaim(t *testing.T) {
	pg, err := OpenMySQL(context.Background(), mysqlDSN(t), zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pg.Close() })
	testForwardAttemptExclusiveAfterConcurrentClaim(t, pg)
}

func testForwardAttemptExclusiveAfterConcurrentClaim(t *testing.T, pg *MySQLStore) {
	t.Helper()
	a, _, cmd := queuedAnswerRig(t, false)
	q, _, _ := a.questionCardOf(cmd.SessionID, cmd.WaitID)
	sid := fmt.Sprintf("s-exclusive-%d", time.Now().UnixNano())
	seedTUISession(t, a, "m-q", sid, "codex")
	session, _ := a.sessions.Get(sid)
	q.SessionID = sid
	store := newSessionDeliveryStore(nil)
	if pg != nil {
		store = newSessionDeliveryStore(pg.db)
		repo := NewMysqlSessionRepo(pg)
		if err := repo.SaveSession(session); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_, _ = pg.db.Exec("DELETE FROM session_deliveries WHERE session_id=?", sid)
			_ = repo.DeleteSession(sid)
		})
	}
	a.deliveries = store
	id, err := wire.ReplyDeliveryID(cmd.WaitID, 1)
	if err != nil {
		t.Fatal(err)
	}
	// The repository clock runs after forwardQuestionAnswer has read attempts,
	// before create takes its write lock. Model another caller winning that gap.
	var once sync.Once
	var claimErr error
	store.now = func() time.Time {
		once.Do(func() {
			racer := sessionDelivery{Owner: "other-caller", Recipient: "userA", SessionID: sid, DeliveryID: id, Source: wire.DeliverSourceAskReply, Text: "another answer", State: "pending", CreatedAt: time.Now()}
			if pg != nil {
				_, claimErr = newSessionDeliveryStore(pg.db).create(context.Background(), racer)
			} else {
				store.mu.Lock()
				store.deliveries[deliveryKey(racer.Owner, sid, id)] = racer
				store.mu.Unlock()
			}
		})
		return time.Now()
	}
	_, err = a.forwardQuestionAnswer(context.Background(), "userA", session, q, cmd.WaitID, cmd.Answers, "", "test")
	if claimErr != nil {
		t.Fatal(claimErr)
	}
	if err == nil || err.Error() != wire.ConvReasonAnswerTaken {
		t.Fatalf("concurrent claim was accepted again: %v", err)
	}
	rows, err := store.replyAttempts(context.Background(), sid, cmd.WaitID)
	if err != nil || len(rows) != 1 || rows[0].Owner != "other-caller" {
		t.Fatalf("concurrent claim created duplicate rows: count=%d err=%v", len(rows), err)
	}
}

func waitProjectionRig(t *testing.T) (*App, *wsConn) {
	t.Helper()
	a := newTestApp()
	dc := seedOwnedMachine(a, "userA", "m-waits", "")
	dc.convAnswerCap, dc.convAnswerForwardCap, dc.termDeliverJoinCap = true, true, true
	seedTUISession(t, a, "m-waits", "s-waits", "codex")
	return a, dc
}

func waitItem(n int) wire.ConvItem {
	return wire.ConvItem{ID: fmt.Sprintf("wait-%d", n), Seq: int64(n), Kind: wire.ConvKindWaiting, WaitKind: wire.ConvWaitQuestion, MenuID: fmt.Sprintf("q:call_%d", n), State: wire.ConvWaitOpen, WaitQueued: true, AnswerBy: wire.ConvAnswerByMessage, Questions: []wire.ConvQuestion{{Text: fmt.Sprintf("Question %d?", n), Options: []wire.ConvQuestionOption{{Label: "Yes"}, {Label: "No"}}}}}
}

func ingestWait(t *testing.T, a *App, rev int64, it wire.ConvItem) wire.ConvDelta {
	t.Helper()
	f, _ := wire.NewFrame(wire.TypeConvEvent, wire.ConvDelta{SessionID: "s-waits", Epoch: "epoch-waits", Rev: rev, Op: "upsert", Item: &it})
	out := a.decorateConvReplies("s-waits", f)
	var d wire.ConvDelta
	if out.Type == "" || out.Decode(&d) != nil {
		t.Fatalf("projection not committed: %+v", out)
	}
	return d
}

func TestCodexMultipleQueuedQuestionsEachCard(t *testing.T) {
	a, _ := waitProjectionRig(t)
	for i := 1; i <= 3; i++ {
		ingestWait(t, a, int64(i*4), waitItem(i))
	}
	// No term.questions cache or in-memory projection is required after restart.
	b := newTestApp()
	b.sessions = a.sessions
	b.deliveries = a.deliveries
	seedOwnedMachine(b, "userA", "m-waits", "")
	raw := json.RawMessage(`{"sessionId":"s-waits"}`)
	out, err := b.sessionToolRead(context.Background(), "userA", sessiontools.Pending, raw)
	if err != nil {
		t.Fatal(err)
	}
	items := out.(map[string]any)["interactions"].([]any)
	if len(items) != 3 {
		t.Fatalf("cards=%+v", items)
	}
	for i, item := range items {
		m := item.(map[string]any)
		if m["waitId"] != fmt.Sprintf("q:call_%d", i+1) || m["answerable"] != true {
			t.Fatalf("card order/state=%+v", items)
		}
	}
}

func TestAnswerByMessageForwardsWithoutDaemon(t *testing.T) {
	a, dc := waitProjectionRig(t)
	it := waitItem(1)
	it.WaitQueued = false
	ingestWait(t, a, 7, it)
	a.sessionQuestions.Delete("s-waits")
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	r, code := a.convAnswerAwait(ctx, "userA", wire.ConvAnswer{SessionID: "s-waits", WaitID: it.MenuID, RequestID: "direct", Answers: []wire.ConvAnswerPick{{Picks: []int{0}}}})
	if code != "" || r.Result != wire.ConvAnswerForwarded {
		t.Fatalf("result=%+v code=%s", r, code)
	}
	for _, f := range collectDaemonFrames(dc) {
		if f.Type == wire.TypeConvAnswer {
			t.Fatal("message answer routed to native driver")
		}
	}
	_, card, ok := a.questionCardOf("s-waits", it.MenuID)
	if !ok || card.Answerable {
		t.Fatalf("in-flight reply still answerable: %+v", card)
	}
}

func TestQuestionCardAnswerableFollowsReply(t *testing.T) {
	for _, vendor := range []string{"codex", "deepseek"} {
		t.Run(vendor, func(t *testing.T) {
			a, _ := waitProjectionRig(t)
			if vendor == "deepseek" {
				if err := a.sessions.Start(wire.SessionStarted{SessionID: "s-waits", MachineID: "m-waits", Agent: "deepseek", Vendor: "deepseek-harness", Transport: wire.SessionTransportACP}); err != nil {
					t.Fatal(err)
				}
			}
			it := waitItem(1)
			it.Questions[0].Options[0].Hint = "option hint"
			it.Questions[0].Options[0].Preview = "option preview"
			first := ingestWait(t, a, 10, it)
			if first.Item == nil || first.Item.Questions[0].Options[0].Preview != "option preview" {
				t.Fatalf("preview lost in projected frame: %+v", first.Item)
			}
			request, _ := json.Marshal(map[string]any{"sessionId": "s-waits"})
			public, err := a.sessionToolRead(context.Background(), "userA", sessiontools.Pending, request)
			if err != nil {
				t.Fatal(err)
			}
			if items, ok := public.(map[string]any)["interactions"].([]any); !ok || len(items) != 1 {
				t.Fatalf("public question route lost %s card: %+v", vendor, public)
			}
			encoded, err := json.Marshal(public)
			if err != nil || !strings.Contains(string(encoded), `"description":"option hint"`) || !strings.Contains(string(encoded), `"preview":"option preview"`) {
				t.Fatalf("public question options lost hint or preview: %s (%v)", encoded, err)
			}
			d := sessionDelivery{Owner: "userA", Recipient: "userA", SessionID: "s-waits", DeliveryID: "reply:q:call_1:1", Source: wire.DeliverSourceAskReply, Text: "answer", State: "pending"}
			stored, err := a.deliveries.create(context.Background(), d)
			if err != nil {
				t.Fatal(err)
			}
			// Model the actual lifecycle callback; each phase is persisted, never decorated on read.
			for _, outcome := range []string{"", wire.DeliverWritten, wire.DeliverDelivered} {
				state := "inflight"
				if outcome != "" {
					state = "done"
				}
				stored.State, stored.Outcome = state, outcome
				// Repository transition methods are also used by the receipt handler.
				if outcome == "" {
					a.broadcastDeliveryResult(stored, wire.TermDelivered{Outcome: outcome})
				} else {
					if outcome == wire.DeliverWritten {
						if err := a.deliveries.update(context.Background(), stored); err != nil {
							t.Fatal(err)
						}
					} else {
						if _, err := a.deliveries.refine(context.Background(), stored); err != nil {
							t.Fatal(err)
						}
					}
					stored, err = a.deliveries.lookup(context.Background(), stored.Owner, stored.SessionID, stored.DeliveryID)
					if err != nil {
						t.Fatal(err)
					}
					a.broadcastDeliveryResult(stored, wire.TermDelivered{Outcome: outcome})
				}
				item, ok := a.persistedQuestionItem(stored.SessionID, it.MenuID)
				if !ok || item.Reply == nil {
					t.Fatalf("no persistent reply: %+v", item)
				}
				q := termQuestionsFromItem(stored.SessionID, item)
				if q.Card.Answerable {
					t.Fatalf("reply %s still answerable", outcome)
				}
			}
			pos, _ := a.sessions.repo.LoadSessionWaitPosition("s-waits")
			if pos.Rev <= first.Rev || pos.ProjectionRev != 10 {
				t.Fatalf("position=%+v first=%+v", pos, first)
			}
			// The next daemon frame gets exactly the next relay revision, not source 11.
			next := ingestWait(t, a, 11, wire.ConvItem{ID: "text", Kind: wire.ConvKindText, Seq: 9, Text: "next"})
			if next.Rev != pos.Rev+1 {
				t.Fatalf("relay gap after reply: %+v %+v", pos, next)
			}
			pending, err := a.persistedQuestionInteractions("s-waits")
			if err != nil || len(pending) != 0 {
				t.Fatalf("delivered card pending=%+v err=%v", pending, err)
			}
			// Replayed native open state cannot resurrect the answered card.
			ingestWait(t, a, 12, it)
			q, _, _ := a.questionCardOf("s-waits", it.MenuID)
			if q.Card.Answerable {
				t.Fatal("native replay resurrected answered card")
			}
		})
	}
}

func TestQuestionRetiredWhenUserMovesOn(t *testing.T) {
	for _, source := range []string{"web", "terminal"} {
		t.Run(source, func(t *testing.T) {
			a, _ := waitProjectionRig(t)
			it := waitItem(1)
			ingestWait(t, a, 2, it)
			if source == "web" {
				a.pushQuestionReply(sessionDelivery{Owner: "userA", Recipient: "userA", SessionID: "s-waits", Source: "web", Outcome: wire.DeliverDelivered, CreatedAt: time.Now()})
			} else {
				before, _ := a.sessions.repo.LoadSessionWaitPosition("s-waits")
				d := ingestWait(t, a, 3, wire.ConvItem{ID: "user", Kind: wire.ConvKindUser, Source: "terminal", Seq: 5, Text: "continue"})
				if d.Rev != before.Rev+2 {
					t.Fatalf("retirement and user delta must each own a revision: before=%+v delta=%+v", before, d)
				}
			}
			item, ok := a.persistedQuestionItem("s-waits", it.MenuID)
			if !ok || item.CloseReason != wire.ConvCloseUserMovedOn || item.State != wire.ConvWaitWithdrawn {
				t.Fatalf("not retired: %+v", item)
			}
			_, err := a.answerQuestionCard(context.Background(), "userA", Session{ID: "s-waits"}, sessionToolArgs{MenuID: it.MenuID, Answers: []wire.ConvAnswerPick{{Picks: []int{0}}}})
			if err == nil || err.Error() != wire.ConvReasonAnswerTaken {
				t.Fatalf("retired answer=%v", err)
			}
		})
	}
}

func queueRevisionReply(t *testing.T, a *App) sessionDelivery {
	t.Helper()
	d, err := a.deliveries.create(context.Background(), sessionDelivery{Owner: "userA", Recipient: "userA", SessionID: "s-waits", DeliveryID: "reply:q:call_1:1", Source: wire.DeliverSourceAskReply, Text: "answer", State: "pending"})
	if err != nil {
		t.Fatal(err)
	}
	a.pushQuestionReply(d)
	return d
}

func TestRelayOwnedRevInterleavesDaemonAndReply(t *testing.T) {
	a, _ := waitProjectionRig(t)
	first := ingestWait(t, a, 50, waitItem(1))
	queueRevisionReply(t, a)
	after, _ := a.sessions.repo.LoadSessionWaitPosition("s-waits")
	if after.Rev != first.Rev+1 || after.ProjectionRev != 50 {
		t.Fatalf("reply did not reserve relay revision: first=%+v pos=%+v", first, after)
	}
	next := ingestWait(t, a, 51, wire.ConvItem{ID: "stream", Kind: wire.ConvKindText, Text: "still working"})
	if next.Epoch != first.Epoch || next.Rev != after.Rev+1 {
		t.Fatalf("noncontiguous relay stream: %+v -> %+v", after, next)
	}
	for _, tc := range []struct {
		rev   int64
		epoch string
		want  int64
	}{{next.Rev, next.Epoch, 51}, {after.Rev, after.Epoch, 0}, {next.Rev, "other", 0}} {
		got := a.dshAsks.sinceToSource(wire.ConvSnapshotRequest{SessionID: "s-waits", SinceRev: tc.rev, Epoch: tc.epoch})
		if got.SinceRev != tc.want || tc.want == 0 && got.Epoch != "" || tc.want > 0 && got.Epoch != tc.epoch {
			t.Fatalf("source position: input=%+v got=%+v", tc, got)
		}
	}
}

func TestRelayRevSurvivesRestart(t *testing.T) {
	a, _ := waitProjectionRig(t)
	ingestWait(t, a, 70, waitItem(1))
	queueRevisionReply(t, a)
	before, _ := a.sessions.repo.LoadSessionWaitPosition("s-waits")
	b := newTestApp()
	b.sessions = a.sessions
	b.deliveries = a.deliveries
	next := ingestWait(t, b, 71, wire.ConvItem{ID: "after-restart", Kind: wire.ConvKindText, Text: "resumed"})
	if next.Rev != before.Rev+1 || next.Epoch != before.Epoch {
		t.Fatalf("restart reset outbound position: before=%+v next=%+v", before, next)
	}
	for _, tc := range []struct{ rev, want int64 }{{before.Rev, 0}, {next.Rev, 71}} {
		got := b.dshAsks.sinceToSource(wire.ConvSnapshotRequest{SessionID: "s-waits", SinceRev: tc.rev, Epoch: next.Epoch})
		if got.SinceRev != tc.want || tc.want == 0 && got.Epoch != "" || tc.want > 0 && got.Epoch != next.Epoch {
			t.Fatalf("source after restart: input=%+v got=%+v", tc, got)
		}
	}
}

// A snapshot reply overtakes the broadcast frames queued behind it in the
// session lane; the other viewer must still receive all of them.
func TestPrivateSnapshotReplyKeepsBroadcast(t *testing.T) {
	for name, seeded := range map[string]bool{"watched session": true, "first frame of the session": false} {
		t.Run(name, func(t *testing.T) {
			a, dc := waitProjectionRig(t)
			var last int64
			if seeded {
				last = ingestWait(t, a, 10, waitItem(1)).Rev
			}
			asking, other := fakeWebConn("userA", false), fakeWebConn("userA", false)
			for _, c := range []*wsConn{asking, other} {
				c.setConvWatch([]string{"s-waits"})
				a.hub.addWeb(c)
			}
			a.requestConversationSnapshot(t.Context(), "m-waits", asking, wire.ConvSnapshotRequest{SessionID: "s-waits", RequestID: "mine"})
			var request wire.ConvSnapshotRequest
			if sent := collectDaemonFrames(dc); len(sent) != 1 || sent[0].Decode(&request) != nil {
				t.Fatalf("daemon requests: %+v", sent)
			}
			card, tail := waitItem(2), wire.ConvItem{ID: "tail", Seq: 9, Kind: wire.ConvKindText, Text: "last part"}
			replyFixtureSnapshot(t, a, "s-waits", mustFrame(t, wire.TypeConvSnapshot, wire.ConvSnapshot{SessionID: "s-waits", RequestID: request.RequestID, Epoch: "epoch-waits", Rev: 12, Items: []wire.ConvItem{card, tail, {ID: "typed", Seq: 10, Kind: wire.ConvKindUser, Source: "terminal", Text: "never mind"}}}))
			var snap wire.ConvSnapshot
			if nextConvTestFrame(t, asking, wire.TypeConvSnapshot).Decode(&snap) != nil || len(snap.Items) != 3 {
				t.Fatalf("private reply: %+v", snap)
			}
			if seeded {
				// The reply is the only report of a message typed while nobody
				// watched, so it retires the earlier card for everyone.
				pending, err := a.persistedQuestionInteractions("s-waits")
				if err != nil || len(pending) != 1 || pending[0].(map[string]any)["waitId"] != card.MenuID {
					t.Fatalf("pending after the user moved on: %+v %v", pending, err)
				}
				var d wire.ConvDelta
				if nextConvTestFrame(t, other, wire.TypeConvEvent).Decode(&d) != nil || d.Item == nil || d.Item.CloseReason != wire.ConvCloseUserMovedOn || d.Rev != last+1 {
					t.Fatalf("other viewer retirement: %+v after %d", d, last)
				}
				last = d.Rev
				if got := a.dshAsks.sinceToSource(wire.ConvSnapshotRequest{SessionID: "s-waits", Epoch: "epoch-waits", SinceRev: snap.Rev}); snap.Rev != last || got.SinceRev != 10 {
					t.Fatalf("reply position: %d resumes from %d", snap.Rev, got.SinceRev)
				}
			}
			if _, ok := a.persistedQuestionItem("s-waits", card.MenuID); !ok {
				t.Fatal("card first seen in a reply was not recorded")
			}
			for i, item := range []wire.ConvItem{card, tail} {
				replyFixtureSnapshot(t, a, "s-waits", mustFrame(t, wire.TypeConvEvent, wire.ConvDelta{SessionID: "s-waits", Epoch: "epoch-waits", Rev: int64(11 + i), Op: "upsert", Item: &item}))
			}
			for _, want := range []string{card.ID, tail.ID} {
				var d wire.ConvDelta
				if nextConvTestFrame(t, other, wire.TypeConvEvent).Decode(&d) != nil || d.Item == nil || d.Item.ID != want {
					t.Fatalf("other viewer: got %+v want %s", d, want)
				}
				if last != 0 && d.Rev != last+1 {
					t.Fatalf("other viewer revision %d after %d", d.Rev, last)
				}
				last = d.Rev
			}
		})
	}
}

func TestDaemonReplayDroppedByProjectionRev(t *testing.T) {
	a, _ := waitProjectionRig(t)
	ingestWait(t, a, 90, waitItem(1))
	queueRevisionReply(t, a)
	before, _ := a.sessions.repo.LoadSessionWaitPosition("s-waits")
	for _, rev := range []int64{89, 90} {
		item := waitItem(1)
		frame, _ := wire.NewFrame(wire.TypeConvEvent, wire.ConvDelta{SessionID: "s-waits", Epoch: "epoch-waits", Rev: rev, Op: "upsert", Item: &item})
		if out := a.decorateConvReplies("s-waits", frame); out.Type != "" {
			t.Fatalf("replayed daemon frame was broadcast: sourceRev=%d out=%+v", rev, out)
		}
	}
	after, _ := a.sessions.repo.LoadSessionWaitPosition("s-waits")
	if before.Rev != after.Rev || before.ProjectionRev != after.ProjectionRev {
		t.Fatalf("replay changed position: %+v -> %+v", before, after)
	}
}

func TestGapSnapshotCarriesRelayRev(t *testing.T) {
	a, _ := waitProjectionRig(t)
	item := waitItem(1)
	ingestWait(t, a, 100, item)
	queueRevisionReply(t, a)
	before, _ := a.sessions.repo.LoadSessionWaitPosition("s-waits")
	frame, _ := wire.NewFrame(wire.TypeConvSnapshot, wire.ConvSnapshot{SessionID: "s-waits", Epoch: "epoch-waits", Rev: 100, Items: []wire.ConvItem{item}})
	out := a.decorateConvReplies("s-waits", frame)
	var snap wire.ConvSnapshot
	if out.Decode(&snap) != nil || snap.Rev != before.Rev || snap.Epoch != before.Epoch || len(snap.Items) != 1 || snap.Items[0].Reply == nil {
		t.Fatalf("gap snapshot lost relay position/reply: %+v before=%+v", snap, before)
	}
}

func TestThreePostTurnQuestionsForwardAsOneMessage(t *testing.T) {
	a, dc := waitProjectionRig(t)
	item := waitItem(1)
	item.WaitQueued = false
	item.AnswerBy = wire.ConvAnswerByMessage
	item.Questions = nil
	for i := 0; i < 3; i++ {
		item.Questions = append(item.Questions, wire.ConvQuestion{Text: fmt.Sprintf("Question %d?", i), Options: []wire.ConvQuestionOption{{Index: 0, Label: "Yes"}, {Index: 1, Label: "No"}}})
	}
	ingestWait(t, a, 5, item)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	result, err := a.answerQuestionCard(ctx, "userA", Session{ID: "s-waits", Vendor: "codex"}, sessionToolArgs{MenuID: item.MenuID, Answers: []wire.ConvAnswerPick{{Picks: []int{0}}, {Picks: []int{1}}, {Picks: []int{0}}}})
	if err != nil {
		t.Fatal(err)
	}
	if result == nil {
		t.Fatal("missing reply receipt")
	}
	rows, err := a.deliveries.replyAttempts(ctx, "s-waits", item.MenuID)
	if err != nil || len(rows) != 1 {
		t.Fatalf("three answers must share one delivery: %+v %v", rows, err)
	}
	body, ok := convproj.CodexQuestionReplyBody(rows[0].Text)
	var picks []convproj.CodexQuestionReplyItem
	if !ok || json.Unmarshal([]byte(body), &picks) != nil || len(picks) != 3 {
		t.Fatalf("incomplete native reply body: %s", rows[0].Text)
	}
	for i, pick := range picks {
		want := "Yes"
		if i == 1 {
			want = "No"
		}
		if pick.Answer != want || pick.QuestionItemID != convproj.CodexQuestionItemID("call_1", i) {
			t.Fatalf("answer %d lost its native identity: %+v", i, pick)
		}
	}
	for _, frame := range collectDaemonFrames(dc) {
		if frame.Type == wire.TypeConvAnswer {
			t.Fatal("post-turn message answer incorrectly drove a missing native panel")
		}
	}
}

// Codex 异步提问里没有选项的题（现场形态：options=null，旧 daemon 标 free=false），这一轮被打断后：
// answer_session_menu 带文字作答要收下，并用原生作答标记把原文作为一条消息送出；有选项的题仍不收文字。
func TestPostTurnQuestionWithoutOptionsTakesTextAnswer(t *testing.T) {
	a, dc := waitProjectionRig(t)
	raw, err := os.ReadFile("../daemon/testdata/codex_questions/0.167.0/async-question-postturn-0.167.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	projection := convproj.New(convproj.Options{SessionID: "s-waits", Vendor: convproj.VendorCodex, Version: "0.167.0", Epoch: "recorded"})
	var off int64
	for _, data := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		end := off + int64(len(data)) + 1
		projection.FeedBatchNoDefer([]convproj.Line{{Data: []byte(data), Off: off, End: end}}, time.Now().UnixMilli())
		off = end
		var row struct {
			Payload struct {
				Type string
			}
		}
		if err := json.Unmarshal([]byte(data), &row); err != nil {
			t.Fatal(err)
		}
		if row.Payload.Type == "task_complete" {
			break
		}
	}
	item, ok := projection.QuestionItem("q:call_xb_no_options")
	if !ok || len(item.Questions) != 1 || !item.Questions[0].Free || len(item.Questions[0].Options) != 0 || item.AnswerBy != wire.ConvAnswerByMessage {
		t.Fatalf("recorded question=%+v", item)
	}
	ingestWait(t, a, 5, item)
	withOptions := waitItem(2)
	ingestWait(t, a, 6, withOptions)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	session := Session{ID: "s-waits", Vendor: "codex"}
	if _, err := a.answerQuestionCard(ctx, "userA", session, sessionToolArgs{MenuID: withOptions.MenuID, Answers: []wire.ConvAnswerPick{{Text: "随便"}}}); err == nil || err.Error() != reasonTextUnsupported {
		t.Fatalf("question with options must still refuse text: %v", err)
	}
	result, err := a.answerQuestionCard(ctx, "userA", session, sessionToolArgs{MenuID: item.MenuID, Answers: []wire.ConvAnswerPick{{Text: "Check the recorded question fixture first."}}})
	if err != nil {
		t.Fatal(err)
	}
	if out, _ := result.(map[string]any); out["status"] != "forwarded" {
		t.Fatalf("text answer not forwarded: %+v", result)
	}
	rows, err := a.deliveries.replyAttempts(ctx, "s-waits", item.MenuID)
	if err != nil || len(rows) != 1 {
		t.Fatalf("reply rows=%+v err=%v", rows, err)
	}
	want := convproj.CodexQuestionReply([]convproj.CodexQuestionReplyItem{{Answer: "Check the recorded question fixture first.", Question: "Which fixture should be checked next?", QuestionItemID: convproj.CodexQuestionItemID("call_xb_no_options", 0)}})
	if rows[0].Text != want || rows[0].WhenBusy != "interject" {
		t.Fatalf("reply body=%q want %q", rows[0].Text, want)
	}
	for _, frame := range collectDaemonFrames(dc) {
		if frame.Type == wire.TypeConvAnswer {
			t.Fatal("post-turn text answer drove the terminal")
		}
	}
}

func TestQuestionChangedAlwaysCarriesNewCard(t *testing.T) {
	a, dc := waitProjectionRig(t)
	old := termQuestionsFromItem("s-waits", waitItem(1))
	old.Card.Queued = false
	if err := a.noteSessionQuestions(old); err != nil {
		t.Fatal(err)
	}
	if _, _, present := a.questionCardOf("s-waits", old.Card.WaitID); !present {
		t.Fatal("unchanged native card incorrectly reports menu_changed")
	}
	next := termQuestionsFromItem("s-waits", waitItem(2))
	next.Card.Queued = false
	if err := a.noteSessionQuestions(next); err != nil {
		t.Fatal(err)
	}
	out, err := a.sessionToolRead(context.Background(), "userA", sessiontools.Pending, json.RawMessage(`{"sessionId":"s-waits"}`))
	if err != nil {
		t.Fatal(err)
	}
	items := out.(map[string]any)["interactions"].([]any)
	if len(items) != 1 || items[0].(map[string]any)["waitId"] != next.Card.WaitID || items[0].(map[string]any)["answerable"] != true {
		t.Fatalf("native replacement did not carry its new answerable card: %+v", items)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	session, _ := a.sessions.Get("s-waits")
	_, err = a.answerQuestionCard(ctx, "userA", session, sessionToolArgs{MenuID: old.Card.WaitID, Answers: []wire.ConvAnswerPick{{Picks: []int{0}}}})
	if err == nil || err.Error() != wire.MenuReasonChanged {
		t.Fatalf("replaced native panel should reject the old card: %v", err)
	}
	for _, frame := range collectDaemonFrames(dc) {
		if frame.Type == wire.TypeConvAnswer {
			t.Fatal("replaced card still drove native terminal")
		}
	}
}
