package relay

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/charmbracelet/x/ansi"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/kit/digest"
	"github.com/lumenlanai/kite/kit/ids"
	"github.com/lumenlanai/kite/kit/jsonx"
	"github.com/lumenlanai/kite/kit/textx"
	"github.com/lumenlanai/kite/lib/termsnap"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

// 智能体可通过 MCP 启动、读取和介入有人在看的 PTY 会话。
//
// 与网页「新终端」对等：同一份 relay 会话状态、同一处守门（relayTermInput / selectTermMenuAs /
// stopSessionAs / killSessionAs / deleteSessionAs / reopenSessionAs 都是网页那一侧抽出来的原函数），
// 不另造简化接口。写操作只开在带身份的远程 MCP 上；会话内智能体的本地 MCP 仍只读。

const (
	startedViaWeb    = "web"
	startedViaAction = "action"
	startedViaMCP    = "mcp"
)

var interruptConfirmWindow = wire.InterruptConfirmWindow

// startedViaForSource 把 startUserSession 的派发来源映射成对外的发起渠道。
// debug_tunnel 是用户在调试页工具条上点的「起新对话」，属于网页。
func startedViaForSource(source string) string {
	switch source {
	case "session_mcp":
		return startedViaMCP
	case "debug_tunnel", "task_web":
		return startedViaWeb
	}
	return ""
}

// resolveSessionStartedVia 在 session.started 登记前判定发起渠道。只信 relay 自己的记录：
// 行动身份（relay 已校验过）→ relay 派发时记下的来源 → 网页（带 requestId 的 session.start
// 只有网页发）；都不是（daemon 重挂 / 恢复回流）返回空，由 SessionStore.Start 保留首登记的那一次。
func (a *App) resolveSessionStartedVia(ev wire.SessionStarted) string {
	// 只读不删：登记成功后由调用方删（可靠投递会重试，判定之后、落库之前失败时记录还得在）。
	recorded, hasRecord := a.sessionOrigins.Load(ev.SessionID)
	if ev.ActionProjectID != "" {
		return startedViaAction
	}
	if hasRecord {
		if via, _ := recorded.(string); via != "" {
			return via
		}
	}
	if strings.HasPrefix(ev.RequestID, "mcp_shell_") {
		return startedViaMCP
	}
	if strings.TrimSpace(ev.RequestID) != "" && !strings.HasPrefix(ev.RequestID, "mcp_") {
		return startedViaWeb
	}
	return ""
}

// noteSessionMenu 记下 PTY 会话此刻停着的选项菜单（最近一帧；空菜单 = 菜单消失，清掉）。
func (a *App) noteSessionMenu(ev wire.TermMenu) {
	defer saNotifySessionSA(a.sessions, ev.SessionID)
	previous, _ := a.currentSessionMenu(ev.SessionID)
	defer a.noteMemberMenu(ev, previous)
	if ev.MenuID == "" || len(ev.Options) == 0 {
		a.sessionMenus.Store(ev.SessionID, ev)
		return
	}
	a.sessionMenus.Store(ev.SessionID, ev)
}

// currentSessionMenu 取会话此刻的菜单；会话已不在跑时顺手清掉（菜单是实时态，结束后不再成立）。
func (a *App) currentSessionMenu(sessionID string) (wire.TermMenu, bool) {
	v, ok := a.sessionMenus.Load(sessionID)
	if !ok {
		return wire.TermMenu{}, false
	}
	if s, found := a.sessions.Get(sessionID); !found || !s.Running {
		a.sessionMenus.Delete(sessionID)
		return wire.TermMenu{}, false
	}
	m, _ := v.(wire.TermMenu)
	return m, m.MenuID != ""
}

// pushSessionMenus 在网页连上（含重连）时，把此刻停在选项菜单上的在跑会话的当前菜单补发给这一条连接。
// 菜单帧只在变化时直播；不补的话，刷新后已经停在菜单上的会话要等下一帧才被网页认出来，
// 「等你决定」牌堆里会暂时缺这张卡。只读补发，不改菜单语义，也不进会话记录；
// 已结束的会话不补（currentSessionMenu 顺手清掉），账号看不到的会话不补（与直播同一道 sessionAccessibleTo）。
func (a *App) pushSessionMenus(c *wsConn) {
	type pending struct {
		sid  string
		menu wire.TermMenu
	}
	var menus []pending
	a.sessionMenus.Range(func(k, _ any) bool {
		sid, _ := k.(string)
		if sid == "" {
			return true
		}
		if m, ok := a.currentSessionMenu(sid); ok && len(m.Options) > 0 && a.sessionAccessibleTo(c.actor, sid) {
			menus = append(menus, pending{sid, m})
		}
		return true
	})
	sort.Slice(menus, func(i, j int) bool { return menus[i].sid < menus[j].sid })
	sent := make([]pending, 0, len(menus))
	for _, p := range menus {
		// 建连时队列里还有快照等着发：用到一半就停，宁可少补几张，也不能把慢连接顶到断线。
		if len(c.send) >= cap(c.send)/2 {
			break
		}
		f, err := wire.NewFrame(wire.TypeTermMenu, p.menu)
		if err != nil || !c.enqueue(f) {
			continue
		}
		sent = append(sent, p)
	}
	// 补发与直播并行：补发期间菜单若已变化或消失，直播帧可能先于旧快照到达，网页会被旧菜单盖住。
	// 补完再对一遍，不一致就把最新状态（消失则空菜单）再发一帧。
	for _, p := range sent {
		cur, ok := a.currentSessionMenu(p.sid)
		if ok && cur.MenuID == p.menu.MenuID {
			continue
		}
		if !ok {
			cur = wire.TermMenu{SessionID: p.sid, Options: []wire.TermMenuOption{}, HighlightIndex: -1}
		}
		if f, err := wire.NewFrame(wire.TypeTermMenu, cur); err == nil {
			c.enqueue(f)
		}
	}
}

// ── 审计里分得清「是智能体经 MCP 做的、哪一枚凭据」──

type sessionToolAgentKey struct{}

func withSessionToolAgent(ctx context.Context, c agentCredential) context.Context {
	ctx = context.WithValue(ctx, sessionToolAgentKey{}, c)
	return ext.WithToolCaller(ctx, ext.AgentCaller(c))
}

// sessionToolAuditExtra 是 MCP 写操作的审计明细前缀：来源 + 凭据标识（不是秘密；用户在「智能体接入」页认得它）。
func sessionToolAuditExtra(ctx context.Context) string {
	return "source=session_mcp" + sessionToolCredentialSuffix(ctx)
}

// sessionToolCredentialSuffix 只给凭据那一段（起会话的审计明细已自带 source=，不重复）。
func sessionToolCredentialSuffix(ctx context.Context) string {
	if c, ok := ctx.Value(sessionToolAgentKey{}).(agentCredential); ok && c.ID != "" {
		return " credential=" + c.ID
	}
	return ""
}

// ── 列表与详情：谁起的、在哪台机器、是否在等人 ──

// sessionWaitingMenu 只给应答要用的两样：menuId 与选项。不带菜单问句——全屏界面下问句从屏幕模型里
// 取不准（真机门：取到了上面的回答正文），给一个可能错的问句反而误导；要上下文就读屏。
type sessionWaitingMenu struct {
	Prompt  string                `json:"prompt,omitempty"`
	MenuID  string                `json:"menuId"`
	Options []wire.TermMenuOption `json:"options"`
	// OwnerOnly：只能由用户本人回答，智能体别试。
	OwnerOnly bool `json:"ownerOnly"`
	// Multi：多选题，答时用 optionIndexes 一次给全。
	Multi bool `json:"multi,omitempty"`
}

// sessionWaiting 回答「这个会话是不是停在那里等人」。reason 取值：approval（待审批）/ review（待评审）/
// menu（停在选项或确认菜单上，附选项）/ native_prompt（停在智能体原生提示上，没识别出选项）。
type sessionWaiting struct {
	Reason            string              `json:"reason"`
	BatchID           string              `json:"batchId,omitempty"`
	Menu              *sessionWaitingMenu `json:"menu,omitempty"`
	Count             int                 `json:"count,omitempty"`
	Questions         []wire.Question     `json:"questions,omitempty"`
	QuestionsComplete *bool               `json:"questionsComplete,omitempty"`
	OpenKeys          []string            `json:"openKeys,omitempty"`
	QuestionMode      string              `json:"questionMode,omitempty"`
	// 提问卡（reason=question 且这一问有对话卡）：waitId 就是 answer_session_menu 的 menuId；answerable=true 时只走那个工具。
	WaitID     string `json:"waitId,omitempty"`
	Answerable *bool  `json:"answerable,omitempty"`
	Phase      string `json:"phase,omitempty"`
}

type sessionToolView struct {
	NativeQueue          *wire.ConvQueue      `json:"nativeQueue,omitempty"`
	Subtasks             *sessionSubtasksView `json:"subtasks,omitempty"`
	ModelStop            any                  `json:"modelStop,omitempty"`
	PendingDeliveryCount *int                 `json:"pendingDeliveryCount,omitempty"`
	Session
	MachineName string `json:"machineName,omitempty"`
	TitleAuto   bool   `json:"titleAuto"`
	// EffortEffective 是插件读回的实际生效思考深度（只取 daemon 的 runtime_options；
	// 不拿 session.effort 所选的档位顶替）。空 = 未知（没有选深度，或还没读回）。
	EffortEffective string          `json:"effortEffective,omitempty"`
	Waiting         *sessionWaiting `json:"waiting,omitempty"`
	// ResumeText：恢复时带的话送到哪一步了（pending / delivered / waiting / unconfirmed / failed）；没带话的恢复没有这一项。
	ResumeText *resumeTextStatus `json:"resumeText,omitempty"`
}

type sessionPendingIndex struct {
	approvals map[string]bool
	reviews   map[string]bool
}

func (a *App) sessionPendingIndexFor(owner string) sessionPendingIndex {
	idx := sessionPendingIndex{approvals: map[string]bool{}, reviews: map[string]bool{}}
	for _, v := range a.approvals.Pending() {
		if a.ownsMachine(owner, v.MachineID) {
			idx.approvals[v.Req.SessionID] = true
		}
	}
	for _, v := range a.reviews.Pending() {
		if a.ownsMachine(owner, v.MachineID) {
			idx.reviews[v.Req.SessionID] = true
		}
	}
	return idx
}

func (a *App) sessionToolViewOf(s Session, idx sessionPendingIndex) sessionToolView {
	if s.ArchivedAt != nil {
		return a.archivedSessionToolView(s)
	}
	view := sessionToolView{
		Session: a.decorateSessionView(nil, s), TitleAuto: s.TitleSource == "default" || s.TitleSource == "ai",
	}
	view.Subtasks = a.sessionSubtasksOf(s, time.Now())
	if s.RuntimeOptions != nil && wire.EffortValueValid(s.RuntimeOptions.Effort) {
		view.EffortEffective = s.RuntimeOptions.Effort
	}
	if count := a.pendingSessionDeliveries(s.ID); count >= 0 {
		view.PendingDeliveryCount = &count
	}
	if st, ok := a.resumeTexts.get(s.ID); ok {
		view.ResumeText = &st
	}
	// 机器显示名：查不到名字就不说（不拿机器标识顶替）。
	if m, ok := a.registry.Get(s.MachineID); ok {
		if name := strings.TrimSpace(m.DisplayName); name != "" {
			view.MachineName = name
		} else if host := strings.TrimSpace(m.Hostname); host != "" {
			view.MachineName = host
		}
	}
	view.Waiting = a.sessionWaitingOf(s, idx)
	return view
}

// sessionWaitingOf says what a live session is stopped for, nil when it is not.
func (a *App) sessionWaitingOf(s Session, idx sessionPendingIndex) *sessionWaiting {
	if !s.Running || s.SuspendedAt != nil {
		return nil
	}
	switch {
	case idx.approvals[s.ID]:
		return &sessionWaiting{Reason: "approval"}
	case idx.reviews[s.ID]:
		return &sessionWaiting{Reason: "review"}
	}
	q, hasQuestion := a.currentSessionQuestions(s.ID)
	m, hasMenu := a.currentSessionMenu(s.ID)
	if hasMenu && (!hasQuestion || q.Mode == "queued") {
		return &sessionWaiting{Reason: "menu", Menu: &sessionWaitingMenu{MenuID: m.MenuID, Prompt: m.Prompt, Options: m.Options, Multi: m.Multi, OwnerOnly: a.menuOwnerOnly(s.MachineID, m)}}
	}
	if hasQuestion {
		waiting := &sessionWaiting{Reason: "question", BatchID: q.BatchID, Count: q.Count, Questions: q.Questions, QuestionsComplete: &q.Complete, OpenKeys: q.OpenKeys, QuestionMode: q.Mode}
		if q.Card != nil {
			answerable := q.Card.Answerable
			waiting.WaitID, waiting.Answerable, waiting.Phase = q.Card.WaitID, &answerable, q.Card.Phase
		}
		return waiting
	}
	if s.Blocked {
		return &sessionWaiting{Reason: "native_prompt"}
	}
	return nil
}

func (a *App) sessionToolViews(owner string, list []Session) []sessionToolView {
	idx := a.sessionPendingIndexFor(owner)
	out := make([]sessionToolView, 0, len(list))
	for _, s := range list {
		view := a.sessionToolViewOf(s, idx)

		out = append(out, view)
	}
	return out
}

// readSessionScreen 是 read_session_screen：只回屏幕明文与是否在等人，不带历史帧。
func (a *App) readSessionScreen(ctx context.Context, owner string, s Session, lineLimits ...int) (any, error) {
	if !a.memberControlAllowed(ctx, s) {
		return nil, errors.New("not_dispatcher")
	}
	if wire.IsTerminalKind(s.Kind) {
		return nil, errors.New("shell_requires_user")
	}
	lines := 0
	if len(lineLimits) > 0 {
		lines = lineLimits[0]
	}

	if !s.TUI {
		return nil, fmt.Errorf("not_terminal_session")
	}
	view := a.sessionToolViewOf(s, a.sessionPendingIndexFor(owner))
	out := map[string]any{"sessionId": s.ID, "running": s.Running, "source": "daemon_terminal_snapshot", "complete": false}
	if view.Waiting != nil {
		out["waiting"] = view.Waiting
	}
	snapshot, err := a.readSessionToolSnapshot(ctx, s)
	if err != nil {
		return nil, err
	}
	data, e := base64.StdEncoding.DecodeString(snapshot.DataB64)
	if e != nil || len(data) > 1<<20 {
		return nil, fmt.Errorf("snapshot_invalid_or_oversize")
	}
	text, hint := sessionScreenText(s.Vendor, data)
	if hint != "" {
		out["inputHint"] = hint
	}
	if lines > 0 {
		all := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
		if len(all) > lines {
			text = strings.Join(all[len(all)-lines:], "\n")
			out["truncated"] = true
		}
	}
	out["text"] = text
	out["throughSeq"] = snapshot.LastSeq
	if snapshot.Cols > 0 {
		out["cols"], out["rows"] = snapshot.Cols, snapshot.Rows
	}
	return out, nil
}

// sessionScreenText 是读屏导出的明文：去掉快照固定的前导 CAN（\x18，快照的复位前缀，不是屏上的字）；Claude 输入框里
// 整段暗色的灰字（输入建议、占位、排队提示）不是谁敲进去的字，按空框导出，原文另给 hint。只看最下面那个「❯」所在的行。
func sessionScreenText(vendor string, data []byte) (text, hint string) {
	raw := strings.TrimPrefix(string(data), "\x18")
	if wire.VendorOf(vendor) == "claude-code" {
		lines := strings.Split(raw, "\n")
		for i := len(lines) - 1; i >= 0; i-- {
			at := strings.Index(lines[i], "❯")
			if at < 0 {
				continue
			}
			if termsnap.ClaudeHintLine(lines[i], true) {
				hint = strings.TrimSpace(ansi.Strip(lines[i][at+len("❯"):]))
				cr := ""
				if strings.HasSuffix(lines[i], "\r") {
					cr = "\r"
				}
				lines[i] = lines[i][:at] + "❯" + cr
				raw = strings.Join(lines, "\n")
			}
			break
		}
	}
	return ansi.Strip(raw), hint
}

// ── 输入：与网页「填入 / 发送」同一字节规则（apps/kite-web/src/util/termDraft.ts） ──

// 最低支持版本已上报 CapTermInputPasteV1 后删除此兼容路径。
// sessionInputBracketedVendors 与旧网页 vendorSupportsBracketedPaste 同一份名单：多行按粘贴整段插入，
// 不让 TUI 把 \n 当回车逐行提交。名单外的家回退裸文本；空厂商按支持处理（与网页一致）。
var sessionInputBracketedVendors = map[string]bool{"claude-code": true, "codex": true, "opencode": true, "kimi": true, "shell": true}

func sessionInputSupportsBracketedPaste(vendor string) bool {
	return vendor == "" || sessionInputBracketedVendors[vendor]
}

func legacyTerminalPaste(session Session, text string) string {
	if text != "" &&
		(strings.Contains(text, "\n") || session.Vendor == "codex" || session.Vendor == "claude-code") &&
		session.Transport != wire.SessionTransportACP && sessionInputSupportsBracketedPaste(session.Vendor) {
		return "\x1b[200~" + text + "\x1b[201~"
	}
	return text
}

// sessionInputEnterSettle 只给不带新送达路径的旧版 daemon。
// 时序与网页 enterSettleMs 一致，避免粘贴探测窗内的回车被当成换行。
func sessionInputEnterSettle(vendor string) time.Duration {
	if vendor == "codex" {
		return 320 * time.Millisecond
	}
	return 80 * time.Millisecond
}

// sessionInputSleepFn 可在测试里替换（setSessionInputSleep），免得用例真等那一拍。原子读写：改投新主持的
// 转发在 goroutine 里送输入，用例收尾还原替换时它可能还在途。
var sessionInputSleepFn atomic.Pointer[func(time.Duration)]

func sessionInputSleep(d time.Duration) {
	if f := sessionInputSleepFn.Load(); f != nil {
		(*f)(d)
		return
	}
	time.Sleep(d)
}

// sessionInputPartialError preserves the public code while marking that an
// earlier frame was accepted. Internal retries must not replay its paste.
type sessionInputPartialError struct{ cause error }

func (e *sessionInputPartialError) Error() string { return e.cause.Error() }
func (e *sessionInputPartialError) Unwrap() error { return e.cause }

func (a *App) sendSessionToolInput(ctx context.Context, owner string, s Session, p sessionToolArgs) (any, error) {
	if !a.memberControlAllowed(ctx, s) {
		return nil, errors.New("not_dispatcher")
	}
	if !s.TUI {
		return nil, fmt.Errorf("not_terminal_session")
	}
	// 远端原生 shell 终端不开给智能体打字：那等于绕开授权中心执行命令（跨机执行一律走 run_remote_shell）。
	if wire.IsTerminalKind(s.Kind) {
		return nil, fmt.Errorf("shell_requires_user")
	}
	// 正文不许夹控制序列：ESC 会提前闭合粘贴包裹、\r 会越过 submit 直接提交、NUL 无意义。
	if strings.ContainsAny(p.Text, "\x00\x1b\r") {
		return nil, fmt.Errorf("invalid_text")
	}
	keyBytes := make([]string, 0, len(p.Keys))
	for _, k := range p.Keys {
		b, ok := sessiontools.InputKeys[k]
		if !ok {
			return nil, fmt.Errorf("invalid_key")
		}
		keyBytes = append(keyBytes, b)
	}
	if p.Text == "" && len(keyBytes) == 0 && !p.Submit {
		return nil, fmt.Errorf("empty_input")
	}
	// F19：替用户转达时在正文前加来源标注，接收方据此分得清「用户本人」与「转达」。
	relayDetail := ""
	if p.Relay != nil && p.Text != "" {
		label, verified := a.relayInputLabel(ctx, owner, p.Relay, p.Text)
		p.Text = label + p.Text
		relayDetail = " relayed=1 verified=" + strconv.FormatBool(verified)
		if p.Relay.DecisionID != "" {
			relayDetail += " decision=" + textx.TruncForAudit(p.Relay.DecisionID)
		}
		// 验证通过的转达才进册（来源 relay_answer）：接收方在 get_notice_refs 的清单里核实它；没验证过的不进册（NT I5）。
		if verified {
			ref := wire.NoticeRef{Kind: wire.NoticeRefDecision, ID: p.Relay.DecisionID}
			if d, found, err := a.decisions.GetDecision(ctx, owner, p.Relay.DecisionID); err == nil && found {
				ref.Label = noticeLabel(textx.TruncRunes(strings.Join(strings.Fields(d.Question), " "), 24))
			}
			p.notice = &sessionToolNotice{Source: noticeSourceRelayAnswer, Refs: []wire.NoticeRef{ref}}
		}
	}
	if p.Text != "" && p.Submit && len(keyBytes) == 0 && p.BatchID == "" {
		id := p.DeliveryID
		if id == "" {
			id = sessionCommandID(owner, p.Key+"\x00"+sessionToolCredentialSuffix(ctx))
		}
		// 先落库再发（NT I2）：编号记不下来，这条输入不送。
		if p.notice != nil {
			if err := a.putNoticeRefs(ctx, owner, s.ID, id, noticeText{Body: p.Text, Refs: p.notice.Refs}, p.notice.Source); err != nil {
				a.log.Warn("relay: 通知的编号没能落库，这条输入先不送", zap.String("session", s.ID), zap.Error(err))
				return nil, errDeliveryUnavailable
			}
		}
		whenBusy := p.WhenBusy
		if whenBusy == "" {
			callerSession, _ := dispatcherFromContext(ctx)
			whenBusy = a.defaultWhenBusy(ctx, callerSession, s)
		}
		if p.WaitTurnEnd || (whenBusy == "queue" && s.Vendor != "codex") || (p.WhenBusy != "interject" && a.updateWindowHolds(s).id != "") {
			if out, handled, err := a.mcpStageForTurnEnd(ctx, owner, s, id, p.Text, stagedSourceMCPInput, p.WhenBusy == "interject"); handled {
				return out, err
			}
		}
		d, err := a.queueSessionDelivery(ctx, owner, s.ID, id, p.Text, "mcp", nil, deliveryOpts{WhenBusy: whenBusy}, relayDetail)
		if err != nil {
			return d, err
		}
		d = a.awaitDeliveryReceipt(ctx, d)
		return a.withQuestionRef(sessionDeliveryReceipt{sessionDelivery: d, Receipt: receiptOf(d), QueuedUntil: a.queuedUntilOf(d, s)}), nil
	}
	// Prevalidate the whole operation. Only validation + the first enqueue is
	// serialized with question updates, never the enter-settle pause. Once
	// accepted, a batch change cannot truncate this operation.
	lock := a.questionInputLock(s.ID)
	lock.Lock()
	locked := true
	defer func() {
		if locked {
			lock.Unlock()
		}
	}()
	// 作答来源：逐键作答落在一张提问卡所在的批次上时，随按键带 via=agent 与卡编号，daemon 据此记 answeredVia。
	var inputVia, inputWaitID string
	guardQuestion := func() error {
		if p.Relay != nil && p.Relay.From == "user" {
			inputVia = wire.ConvViaTerminal
			return nil
		}
		q, waiting := a.currentSessionQuestions(s.ID)
		// M1：卡能在这里答时，智能体只走 answer_session_menu；批次过期也回这个码，让调用方换路而不是重读屏再按一遍。
		if waiting && p.BatchID != "" && q.Card != nil && q.Card.Answerable {
			a.audit.Log(AuditEntry{Kind: AuditSessionPrompt, Actor: owner, MachineID: s.MachineID, SessionID: s.ID, Result: "denied", Detail: sessionToolAuditExtra(ctx) + " channel=terminal reason=" + reasonQuestionCardActive})
			return questionCardActiveError(q.Card)
		}
		if waiting && p.BatchID != q.BatchID || !waiting && p.BatchID != "" {
			return errors.New("question_changed")
		}
		if waiting && q.Card != nil {
			inputVia, inputWaitID = wire.ConvViaAgent, q.Card.WaitID
		}
		return nil
	}
	if err := guardQuestion(); err != nil {
		return nil, err
	}
	sentSomething := false
	send := func(data string) error {
		code := a.relayTermInput(owner, nil, wire.TermInput{SessionID: s.ID, DataB64: base64.StdEncoding.EncodeToString([]byte(data)), Via: inputVia, WaitID: inputWaitID})
		if locked {
			lock.Unlock()
			locked = false
		}
		if code != "" {
			err := errors.New(code)
			if sentSomething {
				return &sessionInputPartialError{cause: err}
			}
			return err
		}
		return nil
	}
	submittedWithPaste := false
	if p.Text != "" {
		if len(keyBytes) == 0 && a.hub.DaemonSupportsTermPaste(s.MachineID) {
			command := wire.TermInput{
				SessionID: s.ID, DataB64: base64.StdEncoding.EncodeToString([]byte(p.Text)),
				Paste: true, Submit: p.Submit, Via: inputVia, WaitID: inputWaitID,
			}
			err := a.toolTermInput(ctx, owner, s.MachineID, command, func() {
				lock.Unlock()
				locked = false
			})
			if err != nil {
				return nil, err
			}
			submittedWithPaste = p.Submit
		} else if err := send(legacyTerminalPaste(s, p.Text)); err != nil {
			return nil, err
		}
		sentSomething = true
	}
	for _, b := range keyBytes {
		if err := send(b); err != nil {
			return nil, err
		}
		sentSomething = true
	}
	if p.Submit && !submittedWithPaste {
		if sentSomething {
			sessionInputSleep(sessionInputEnterSettle(s.Vendor))
		}
		if err := send("\r"); err != nil {
			return nil, err
		}
	}
	detail := sessionToolAuditExtra(ctx) + " channel=terminal chars=" + strconv.Itoa(len([]rune(p.Text))) + " submit=" + strconv.FormatBool(p.Submit) + relayDetail
	if len(p.Keys) > 0 {
		detail += " keys=" + strings.Join(p.Keys, ",")
	}
	a.audit.Log(AuditEntry{Kind: AuditSessionPrompt, Actor: owner, MachineID: s.MachineID, SessionID: s.ID, Result: "delivered", Detail: detail})
	out := map[string]any{"status": "delivered", "sessionId": s.ID, "submitted": p.Submit, "executionConfirmed": false}
	if p.Submit {
		// 老路径（这台机器的 daemon 还不会自己计停顿 / 读屏确认，或带了 keys）：只能说写出去了，无从确认。
		out["submit"] = wire.TermSubmitSent
		if !a.hub.DaemonSupportsTermSubmit(s.MachineID) {
			out["submitReason"] = "native_input"
		}
	}
	return out, nil
}

// menuAnswerFromArgs 把 MCP 的 optionIndex / optionIndexes / text 对着此刻的菜单理成一次点选；形状不对直接回原因码。
// 题目层面的最终对错（这一项收不收字、读回是否一致）仍由 daemon 对着屏幕判。
func menuAnswerFromArgs(m wire.TermMenu, p sessionToolArgs) (wire.TermMenuSelect, error) {
	cmd := wire.TermMenuSelect{SessionID: p.SessionID, MenuID: m.MenuID, Text: p.Text}
	kinds := map[int]string{}
	for _, o := range m.Options {
		kinds[o.Index] = o.Kind
	}
	if m.Multi {
		if len(p.OptionIndexes) == 0 {
			return cmd, errors.New(wire.MenuReasonPicksInvalid)
		}
		for _, idx := range p.OptionIndexes {
			kind, ok := kinds[idx]
			if !ok {
				return cmd, errors.New(wire.MenuReasonOutOfRange)
			}
			if kind == wire.ConvOptionSubmit || kind == wire.ConvOptionChat {
				return cmd, errors.New(wire.MenuReasonPicksInvalid)
			}
		}
		cmd.Picks = p.OptionIndexes
		cmd.OptionIndex = p.OptionIndexes[0]
		return cmd, nil
	}
	if len(p.OptionIndexes) > 0 {
		return cmd, errors.New(wire.MenuReasonPicksInvalid)
	}
	if p.OptionIndex == nil {
		return cmd, errors.New("invalid_arguments")
	}
	kind, ok := kinds[*p.OptionIndex]
	if !ok {
		return cmd, errors.New(wire.MenuReasonOutOfRange)
	}
	cmd.OptionIndex = *p.OptionIndex
	switch {
	case kind == wire.ConvOptionFreeText && strings.TrimSpace(p.Text) == "":
		return cmd, errors.New(wire.MenuReasonTextRequired)
	case kind != wire.ConvOptionFreeText && p.Text != "":
		return cmd, errors.New(wire.MenuReasonTextRejected)
	}
	return cmd, nil
}

// menuIsQuestion：这张菜单是提问菜单（多选、或带「自己填写 / 聊聊这个问题」行），而不是审批与普通选项。
func menuIsQuestion(m wire.TermMenu) bool {
	if m.Multi {
		return true
	}
	for _, o := range m.Options {
		if o.Kind == wire.ConvOptionFreeText || o.Kind == wire.ConvOptionChat {
			return true
		}
	}
	return false
}

// legacyMenuAsCard 把对提问菜单的点选换算成对提问卡的作答：选「聊聊这个问题」= discuss；「自己填写」行 = 这题的 text；
// 其余普通项的编号就是卡上选项的编号。多选勾上的自由输入行并入 text。
func legacyMenuAsCard(m wire.TermMenu, cmd wire.TermMenuSelect, waitID string, p sessionToolArgs) sessionToolArgs {
	kinds := map[int]string{}
	for _, o := range m.Options {
		kinds[o.Index] = o.Kind
	}
	out := p
	out.MenuID, out.OptionIndex, out.OptionIndexes, out.Text = waitID, nil, nil, ""
	if !m.Multi {
		switch kinds[cmd.OptionIndex] {
		case wire.ConvOptionChat:
			out.Discuss = true
		case wire.ConvOptionFreeText:
			out.Answers = []wire.ConvAnswerPick{{Text: cmd.Text}}
		default:
			out.Answers = []wire.ConvAnswerPick{{Picks: []int{cmd.OptionIndex}}}
		}
		return out
	}
	pick := wire.ConvAnswerPick{}
	for _, idx := range cmd.Picks {
		if kinds[idx] == wire.ConvOptionFreeText {
			pick.Text = cmd.Text
			continue
		}
		pick.Picks = append(pick.Picks, idx)
	}
	out.Answers = []wire.ConvAnswerPick{pick}
	return out
}

func (a *App) answerSessionToolMenu(ctx context.Context, owner string, s Session, p sessionToolArgs) (any, error) {
	if !a.memberControlAllowed(ctx, s) {
		return nil, errors.New("not_dispatcher")
	}
	if strings.TrimSpace(p.MenuID) == "" {
		return nil, fmt.Errorf("invalid_arguments")
	}
	// DeepSeek 的提问卡（menuId=ask-<toolCallId>）：答复是一行送达记录，作答 / 再发一次 / 撤回都在这里，读的是网页同一份 reply。
	if isDSHAskWait(p.MenuID) {
		return a.answerDSHAskTool(ctx, owner, s, p)
	}
	// 提问卡（menuId=waitId=q:<tool_use_id>）：与网页同一条 conv.answer 路径；answers / discuss 只对它有意义。
	if strings.HasPrefix(p.MenuID, "q:") || strings.HasPrefix(p.MenuID, "acp:") || len(p.Answers) > 0 || p.Discuss {
		return a.answerQuestionCard(ctx, owner, s, p)
	}
	if p.OptionIndex == nil && len(p.OptionIndexes) == 0 {
		return nil, fmt.Errorf("invalid_arguments")
	}
	m, ok := a.currentSessionMenu(s.ID)
	if !ok {
		return nil, fmt.Errorf("no_menu")
	}
	if m.MenuID != p.MenuID {
		return nil, fmt.Errorf("menu_changed")
	}
	// 菜单在、却没有可点的项：只收用户本人点选的确认框（无编号的工具确认框）。
	if len(m.Options) == 0 {
		a.audit.Log(AuditEntry{Kind: AuditSessionPrompt, Actor: owner, MachineID: s.MachineID, SessionID: s.ID, Result: "denied", Detail: sessionToolAuditExtra(ctx) + " channel=menu reason=user_confirmation_required"})
		return nil, hintedError{code: "user_confirmation_required", hint: agenttext.T(agenttext.ZH, "runtime.session_tool.confirm_in_person", nil)}
	}
	p.SessionID = s.ID
	cmd, err := menuAnswerFromArgs(m, p)
	if err != nil {
		return nil, err
	}
	// 屏上停着的是一张可由工具作答的提问卡：旧口径的点选（optionIndex / optionIndexes / text）换成这张卡的 answers，走同一条作答路径。
	if _, card, ok := a.questionCardOf(s.ID, ""); ok && card != nil && card.Answerable && menuIsQuestion(m) {
		return a.answerQuestionCard(ctx, owner, s, legacyMenuAsCard(m, cmd, card.WaitID, p))
	}
	res, supported, code := a.selectTermMenuAwait(ctx, owner, cmd)
	if code == menuReasonUserConfirmation {
		return nil, hintedError{code: code, hint: agenttext.T(agenttext.ZH, "runtime.session_tool.confirm_in_person", nil)}
	}
	if code != "" {
		return nil, errors.New(code)
	}
	status := "delivered" // 旧 daemon 不回结局：只能说已交给终端
	if supported {
		switch res.Result {
		case wire.TermMenuApplied:
			status = "applied"
		case wire.TermMenuFailed:
			return nil, errors.New(res.Reason) // 菜单已变更 / 选项越界 / 没能按键…… 原因码即报错
		default:
			status = wire.TermMenuUnconfirmed // 等不到 daemon 的回执：如实说没确认，不假装成功
		}
	}
	// 审计只记到选项编号与字数，不记所填内容本身。
	detail := sessionToolAuditExtra(ctx) + " channel=menu option=" + strconv.Itoa(cmd.OptionIndex)
	if len(cmd.Picks) > 0 {
		detail += " picks=" + strconv.Itoa(len(cmd.Picks))
	}
	if cmd.Text != "" {
		detail += " chars=" + strconv.Itoa(len([]rune(cmd.Text)))
	}
	a.audit.Log(AuditEntry{Kind: AuditSessionPrompt, Actor: owner, MachineID: s.MachineID, SessionID: s.ID, Result: status, Detail: detail})
	confirmed := status != wire.TermMenuUnconfirmed && a.awaitMemberMenuChange(ctx, s.ID, p.MenuID)
	out := map[string]any{"status": status, "sessionId": s.ID, "menuId": p.MenuID, "optionIndex": cmd.OptionIndex, "ownerOnly": false, "confirmed": confirmed, "executionConfirmed": false}
	if len(cmd.Picks) > 0 {
		out["optionIndexes"] = cmd.Picks
	}
	return out, nil
}

// executeSessionControl 处理 新增的写工具；handled=false 表示不是这几个工具，交回原分支。
// 中断 / 关闭 / 移除 / 恢复与网页一样**不看**订阅到期锁输入：到期后用户仍要能停下、关掉、清理自己的会话。
func (a *App) executeSessionControl(ctx context.Context, owner, method string, p sessionToolArgs) (any, bool, error) {
	switch method {
	case sessiontools.Interrupt, sessiontools.Close, sessiontools.Remove, sessiontools.Resume, sessiontools.Input, sessiontools.Menu,
		sessiontools.SwitchModel, sessiontools.CancelSwitch, sessiontools.Rename, sessiontools.RequestPermissionSwitch:
	default:
		return nil, false, nil
	}
	if method == sessiontools.Rename {
		title := strings.TrimSpace(p.Title)
		if strings.TrimSpace(p.SessionID) == "" || title == "" || utf8.RuneCountInString(p.Title) > sessiontools.RenameTitleMaxRunes {
			return nil, true, beforeToolEffect(errors.New("invalid_arguments"))
		}
		s, ok := a.sessions.Get(p.SessionID)
		if !ok || !a.sessionAccessibleTo(owner, s.ID) || !a.memberControlAllowed(ctx, s) {
			return nil, true, beforeToolEffect(errors.New("not_found"))
		}
		changed, err := a.renameSession(owner, s.ID, title)
		if errors.Is(err, errSessionNotFound) {
			return nil, true, beforeToolEffect(errors.New("not_found"))
		}
		if err != nil {
			return nil, true, errors.New("session_metadata_save_failed")
		}
		return map[string]any{"sessionId": s.ID, "title": title, "changed": changed}, true, nil
	}
	s, ok := a.sessions.Get(p.SessionID)
	if !ok && method == sessiontools.Remove {
		if archived, visible := a.visibleArchivedSession(ctx, owner, p.SessionID); visible {
			return map[string]any{"status": "archived", "sessionId": archived.ID}, true, nil
		}
	}
	if !ok || !a.ownsMachine(owner, s.MachineID) || !a.sessionAccessibleTo(owner, s.ID) {
		return nil, true, beforeToolEffect(fmt.Errorf("not_found"))
	}
	if method == sessiontools.SwitchModel || method == sessiontools.CancelSwitch || method == sessiontools.RequestPermissionSwitch {
		// 与网页同一道：改会话态属于操控，要过执行态与到期锁输入；成员会话只有主持或本人能调。
		if !a.memberControlAllowed(ctx, s) {
			return nil, true, beforeToolEffect(fmt.Errorf("not_dispatcher"))
		}
		if method == sessiontools.RequestPermissionSwitch {
			out, err := a.requestPermissionAsk(ctx, owner, s, p)
			return out, true, err
		}
		out, err := a.executeSessionSwitchTool(ctx, owner, s, method, p)
		return out, true, err
	}
	extra := sessionToolAuditExtra(ctx)
	switch method {
	case sessiontools.Remove:
		if s.TaskID != "" {
			code := a.archiveSessionAs(ctx, owner, s.ID, extra)
			if code == "not_found" {
				// A concurrent archive may have won while we waited for the lifecycle lock.
				if _, visible := a.visibleArchivedSession(ctx, owner, s.ID); visible {
					code = ""
				}
			}
			if code != "" {
				return nil, true, errors.New(code)
			}
			return map[string]any{"status": "archived", "sessionId": s.ID}, true, nil
		}
		if code := a.deleteSessionAs(ctx, owner, s.ID, extra); code != "" {
			return nil, true, errors.New(code)
		}
		return map[string]any{"status": "removed", "sessionId": s.ID}, true, nil
	case sessiontools.Resume:
		if !a.hub.DaemonOnline(s.MachineID) {
			return nil, true, beforeToolEffect(errors.New("machine.offline"))
		}
		if p.Text != "" {
			if old, ok := a.resumeTexts.get(s.ID); ok && old.key == p.Key {
				return map[string]any{"status": "resuming", "sessionId": s.ID, "resumeText": old}, true, nil
			}
		}
		// 带了话就先判这段话能不能送：判不过整件事不做，免得恢复了却没人说话、调用方还以为话送到了。
		attempt := 0
		if p.Text != "" {
			if err := a.validateResumeText(ctx, s, p.Text); err != nil {
				return nil, true, err
			}
			// 上一段话还没送完，这次又带了另一段：明确拒绝，不能悄悄丢掉后来的一段。
			var ok bool
			if attempt, ok = a.resumeTexts.begin(s.ID, p.Key); !ok {
				return nil, true, hintedError{code: "resume_text_pending", hint: "这个对话上一次恢复时带的话还在等着送（对话恢复好、画面落定后才送，最长约两分钟）。等 get_session 里 resumeText.state 不再是 pending，再决定要不要补一句。"}
			}
		}
		// 行动主对话恢复本行动的成员算「返工」：不再逐个问用户，只判上限——与开成员共用同一个原子的「数 + 占位」。
		release, gateErr := a.reserveForResume(ctx, s)
		if gateErr != nil {
			if attempt != 0 {
				a.resumeTexts.abort(s.ID, attempt)
			}
			return nil, true, gateErr
		}
		code := a.reopenSessionAs(ctx, owner, s.ID, extra, "")
		if code != "" && code != "resuming" {
			if attempt != 0 {
				a.resumeTexts.abort(s.ID, attempt)
			}
			if release != nil {
				release()
			}
			return nil, true, errors.New(code)
		}
		out := map[string]any{"status": "resuming", "sessionId": s.ID}
		if p.Text != "" {
			out["resumeText"] = a.startResumeTextDelivery(ctx, owner, s.ID, p.Text, extra, p.Key, attempt)
		} else {
			a.resumeTexts.clearFinished(s.ID) // 重新恢复：上一次带话的结果不再挂在会话上
		}
		return out, true, nil
	}
	// 结束是幂等的：会话已经结束时再结束一次不是错误，原样告诉调用方「已经结束」。
	if method == sessiontools.Close && s.EndedAt != nil {
		// 换权限时旧进程停了不等于对话关了：不走关闭，它随后会被接回。
		if a.isPermissionSwitching(s.ID) {
			return a.closeDuringPermissionSwitch(ctx, owner, s, extra)
		}
		return map[string]any{"status": "closed", "sessionId": s.ID, "alreadyClosed": true, "resumable": s.Resumable}, true, nil
	}
	if method == sessiontools.Close {
		if _, failed, ok := a.closeSettleState(s.ID); ok && failed {
			if fromApproval, _ := ctx.Value(approvalCloseKey{}).(bool); !fromApproval {
				return nil, true, hintedError{code: "close_unconfirmed", hint: agenttext.T(agenttext.ZH, "session.close_unconfirmed", nil)}
			}
			a.forgetCloseSettle(s.ID)
		}
	}
	if !(method == sessiontools.Close && s.Phase == wire.PhasePreparing) && (!a.toolTargetRunning(method, s, p) || !a.hub.DaemonOnline(s.MachineID)) {
		return nil, true, beforeToolEffect(fmt.Errorf("session_unavailable"))
	}
	switch method {
	case sessiontools.Interrupt:
		if !s.TUI && !isACPSession(s) {
			return nil, true, fmt.Errorf("not_terminal_session")
		}
		issuedAt := time.Now()
		if code := a.stopSessionAs(owner, "", "session_mcp", s.ID, extra); code != "" {
			return nil, true, errors.New(code)
		}
		cur, found := a.sessions.Get(s.ID)
		if !found || cur.Phase != wire.PhaseTurnRunning {
			return map[string]any{"status": "idle", "sessionId": s.ID, "executionConfirmed": true}, true, nil
		}
		generation := cur.PhaseGeneration
		waitCtx, cancel := context.WithTimeout(ctx, interruptConfirmWindow)
		defer cancel()
		err := sessionTidyNotifierSA.Wait(waitCtx, sessionTidyKeySA{&a.sessions.turnWatch, s.ID}, func(context.Context) (bool, error) {
			if generation != "" {
				_, done, err := a.sessions.TurnDoneByGeneration(s.ID, generation)
				if err == nil && done {
					return true, nil
				}
			}
			if at, ok := a.interruptEndedAt.Load(s.ID); ok && !at.(time.Time).Before(issuedAt) {
				return true, nil
			}
			return false, nil
		}, 0)
		if err == nil {
			return map[string]any{"status": "interrupted", "sessionId": s.ID, "executionConfirmed": true}, true, nil
		}
		return map[string]any{"status": "not_confirmed", "code": "interrupt_not_taken", "sessionId": s.ID, "executionConfirmed": false}, true, nil
	case sessiontools.Close:
		requestID := "mcp_" + uuid.NewString()
		a.noteSessionCloseIntent(ctx, s.ID)
		if code := a.killSessionAs(owner, nil, "", "session_mcp", wire.SessionKill{RequestID: requestID, SessionID: s.ID}, extra); code != "" {
			a.closeIntents.forget(s.ID)
			return nil, true, errors.New(code)
		}
		waitCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
		defer cancel()
		// 契约 J10：挂起（机器掉线）不再让 Running 变 false，要同时看 SuspendedAt——关闭途中掉线仍立即返回，不空等满 8 秒。
		cur, found, err := a.waitSessionSB(waitCtx, s.ID, func(cur Session, found bool) bool {
			return !found || cur.EndedAt != nil || cur.Phase != wire.PhasePreparing && (!cur.Running || cur.SuspendedAt != nil)
		})
		if err == nil {
			return map[string]any{"status": "closed", "sessionId": s.ID, "resumable": found && cur.Resumable}, true, nil
		}
		out := map[string]any{"status": "closing", "sessionId": s.ID}
		if deadline, _, ok := a.closeSettleState(s.ID); ok {
			out["settleBy"] = deadline.UTC().Format(time.RFC3339)
		}
		return out, true, nil

	}
	// 输入与应答菜单：与网页按键同样要过执行态与到期锁输入（relayTermInput / selectTermMenuAs 内还会再判一次）。
	if !a.activeSessionExecutionAllowed(owner, s.ID, "session.mcp") || !a.allowSessionInput(owner, s.MachineID, "") {
		return nil, true, beforeToolEffect(fmt.Errorf("execution_denied"))
	}
	if method == sessiontools.Input {
		out, err := a.sendSessionToolInput(ctx, owner, s, p)
		return out, true, err
	}
	out, err := a.answerSessionToolMenu(ctx, owner, s, p)
	return out, true, err
}

// closeDuringPermissionSwitch 结束一个正在换权限、旧进程已经停下的对话。
func (a *App) closeDuringPermissionSwitch(ctx context.Context, owner string, s Session, extra string) (any, bool, error) {
	a.noteSessionCloseIntent(ctx, s.ID)
	if code := a.killSessionAs(owner, nil, "", "session_mcp", wire.SessionKill{RequestID: "mcp_" + uuid.NewString(), SessionID: s.ID}, extra); code != "" {
		a.closeIntents.forget(s.ID)
		return nil, true, errors.New(code)
	}
	return map[string]any{"status": "closed", "sessionId": s.ID, "resumable": s.Resumable}, true, nil
}

// localSessionAgent 是「有人在看的会话里的智能体」经本地 MCP 调用时的身份：按调用会话单独成一枚，
// 预览与确认绑在这个会话上，审计明细写 credential=session:<会话>，分得清是哪个会话里的智能体做的。
func localSessionAgent(owner, sessionID string) agentCredential {
	return agentCredential{
		ID: "session:" + sessionID, Owner: owner, Name: "对话内智能体", Source: "session",
		Scopes: []string{"machines.read", "sessions.write", "review.request", "release.read", "release.write", "secrets.read", "secrets.write"},
	}
}

const (
	approvalSessionClose  = "session_close"
	approvalSessionRemove = "session_remove"
)

type frozenSessionControl struct {
	SessionID string `json:"sessionId"`
	MachineID string `json:"machineId"`
	Owner     string `json:"owner"`
	RunID     string `json:"runId"`
	Running   bool   `json:"running"`
}

type approvalCloseKey struct{}

func (a *App) agentConfirmSessionControl(ctx context.Context, c agentCredential, name string, raw json.RawMessage) (any, error) {
	input, err := a.consentToolInput(ctx, c, name, raw)
	if err != nil {
		return nil, err
	}
	kind := map[bool]string{false: approvalSessionClose, true: approvalSessionRemove}[name == sessiontools.Remove]
	id, replay, err := a.lookupConsent(ctx, c, kind, input)
	if err != nil || replay != nil {
		return replay, err
	}
	archivedRemoval := func(sid string) (map[string]any, bool) {
		if name != sessiontools.Remove {
			return nil, false
		}
		archived, visible := a.visibleArchivedSession(ctx, c.Owner, sid)
		if !visible || !a.agentMachineAllowed(c, archived.MachineID) {
			return nil, false
		}
		return map[string]any{"status": "archived", "sessionId": archived.ID}, true
	}
	var args struct {
		SessionID string `json:"sessionId"`
		Key       string `json:"-"`
	}
	if jsonx.DecodeStrict(input.Raw, &args) != nil || args.SessionID == "" || len(args.SessionID) > 160 {
		return nil, errInvalidArguments
	}
	args.Key = input.Key
	s, ok := a.sessions.Get(args.SessionID)
	if !ok {
		if result, archived := archivedRemoval(args.SessionID); archived {
			return result, nil
		}
	}
	if !ok || !a.agentMachineAllowed(c, s.MachineID) || !a.sessionAccessibleTo(c.Owner, s.ID) {
		return nil, errors.New("not_found")
	}
	if name == sessiontools.Remove && s.Running && s.SuspendedAt == nil {
		return nil, errors.New("session_running")
	}
	// 换权限时停掉的旧进程不算结束：照在跑的对话走确认。
	switching := a.isPermissionSwitching(s.ID)
	if name == sessiontools.Close && s.EndedAt != nil && !switching {
		// 已经结束：不用再确认，直接告诉调用方（重复结束不报错）。
		return map[string]any{"status": "closed", "sessionId": s.ID, "alreadyClosed": true, "resumable": s.Resumable}, nil
	}
	if name == sessiontools.Close && !switching && (!s.Running || s.SuspendedAt != nil) {
		return nil, errors.New("session_not_running")
	}
	if name == sessiontools.Close {
		t, host, err := a.actionMainCaller(ctx, c)
		if err != nil {
			return nil, err
		}
		// 主持对自己会话里的对话有完全的决定权（用户 2026-11-06）：成员名单里的、主持直接派出的、
		// 以及它们再派出的验证对话，一次调用就关，不再转给用户确认。有没有代号都一样。
		if host && s.TaskID == t.ID && s.ID != t.MainSessionID && s.TaskRole != taskRoleFormer {
			members := map[string]bool{t.MainSessionID: true}
			if t.Codename != "" {
				if a.dossier == nil {
					return nil, errors.New("request_unavailable")
				}
				lanes, err := a.dossier.ListLanes(ctx, t.Owner, t.ID)
				if err != nil {
					return nil, errors.New("request_unavailable")
				}
				for _, lane := range lanes {
					members[lane.SessionID] = lane.SessionID != ""
					for _, id := range lane.History {
						members[id] = true
					}
				}
			}
			// Verification conversations can be dispatched by a roster member.
			seen := map[string]bool{}
			for cur := s; cur.ID != "" && !seen[cur.ID] && cur.TaskID == t.ID; {
				if members[cur.ID] {
					key := args.Key
					if key == "" {
						key, err = ids.Random("")
						if err != nil {
							return nil, errors.New("preview_unavailable")
						}
					}
					encoded, _ := json.Marshal(sessionToolArgs{SessionID: s.ID, Key: "agent-close:roster:" + digest.SHA256Hex(c.ID+":"+key)})
					return a.sessionToolWrite(ctx, c.Owner, name, encoded)
				}
				seen[cur.ID] = true
				parent, ok := a.sessions.Get(cur.DispatchedBySession)
				if !ok {
					break
				}
				cur = parent
			}
		}
	}
	// 行动内一次授权（牵线 H-3）：行动当前主对话收起本行动里已交报告 / 已结束的成员，不再逐个确认。
	if t, g, ok := a.grantForCaller(ctx, c); ok && a.grantCoversTidy(t, g, s, a.grantMachineOwned(t.Owner, s.MachineID)) {
		random, rerr := ids.Random("")
		if rerr != nil {
			return nil, errors.New("preview_unavailable")
		}
		executionKey := digest.SHA256Hex(random)
		if args.Key != "" {
			executionKey = digest.SHA256Hex(c.ID + ":" + args.Key)
		}
		args := sessionToolArgs{SessionID: s.ID, Key: "agent-" + name + ":grant:" + executionKey}
		encoded, _ := json.Marshal(args)
		out, werr := a.sessionToolWrite(ctx, c.Owner, name, encoded)
		if werr != nil {
			return nil, werr
		}
		if m, isMap := out.(map[string]any); isMap {
			m["grant"] = map[string]any{"id": g.ID, "applied": true, "scope": "tidy_reported_members"}
		}
		a.audit.Log(AuditEntry{Kind: AuditActionGrant, Actor: c.Owner, SessionID: s.ID, MachineID: s.MachineID, Result: "used",
			Detail: "task=" + t.ID + " grant=" + g.ID + " caller=" + callerSessionOf(c) + " tool=" + name + " scope=tidy"})
		return out, nil
	}
	view := a.sessionToolViewOf(s, a.sessionPendingIndexFor(c.Owner))
	out := map[string]any{
		"sessionId": s.ID, "title": a.sessionDisplayTitle(s), "agent": s.Agent, "workspace": s.Workspace, "running": s.Running,
	}
	if view.MachineName != "" {
		out["machineName"] = view.MachineName
	}
	if name == sessiontools.Remove {
		out["resumableBeforeRemoval"] = s.Resumable
		out["effect"] = "removed_sessions_cannot_be_resumed"
		// 云鸢判为已结束（或挂起）、机器却离线：机器上的进程可能还在跑，移除只是不再显示它。要把这句告诉用户。
		if !a.hub.DaemonOnline(s.MachineID) && (sessionSuspended(s) || (s.EndedAt != nil && relayJudgedEnd(s.Code))) {
			out["machineOffline"] = true
			out["processMayStillRun"] = true
		}
	} else {
		out["effect"] = "ends_the_running_process"
		// 关的正是某条行动当前的主持：说清关闭后行动没有主持（之后可以再接手），让用户在确认前知道。
		if t, hosted := a.hostedActionOf(s); hosted {
			out["hostOfAction"] = map[string]any{"actionId": t.ID, "codename": t.Codename}
			out["warning"] = agenttext.T(agenttext.ZH, "approval.warn.host_leaves", agenttext.P{"action": t.Codename})
		}
	}
	frozen := frozenSessionControl{SessionID: s.ID, MachineID: s.MachineID, Owner: s.StartedBy, RunID: s.RunID, Running: s.Running}
	subject := a.sessionDisplayTitle(s)
	ap := actionApproval{Kind: kind, TaskID: s.TaskID, Payload: actionApprovalPayload{
		Kind: kind, Subject: subject, MachineIDs: []string{s.MachineID},
	}}
	warning, _ := out["warning"].(string)
	return a.createConsent(ctx, c, id, input, ap, frozen, out, approvalAsk(kind, "", agenttext.P{"name": subject}), warning)
}

func (a *App) executeSessionControlApproval(ctx context.Context, d AgentDecision, ap actionApproval) actionApprovalOutcome {
	frozen, err := decodeFrozenApproval[frozenSessionControl](ap)
	if err != nil {
		return approvalFailure(err)
	}
	s, found := a.sessions.Get(frozen.SessionID)
	if !found {
		return approvalFailure(errors.New("not_found"))
	}
	if s.StartedBy != frozen.Owner || s.MachineID != frozen.MachineID || s.RunID != frozen.RunID || s.Running != frozen.Running {
		return approvalFailure(errors.New("preview_stale"))
	}
	method := sessiontools.Close
	if ap.Kind == approvalSessionRemove {
		method = sessiontools.Remove
	}
	args := sessionToolArgs{SessionID: s.ID, Key: "approval-control:" + d.ID + ":" + fmt.Sprint(ap.Outcome.Attempt)}
	initiator := ap.Payload.Initiator
	ctx = withSessionToolAgent(ctx, agentCredential{ID: initiator.ID, Owner: d.Owner, Machines: initiator.Machines})
	ctx = context.WithValue(ctx, approvalCloseKey{}, true)
	encoded, _ := json.Marshal(args)
	res, err := a.sessionToolWrite(ctx, d.Owner, method, encoded)
	if err != nil {
		return approvalFailure(err)
	}
	switch decodeJournalResult(res)["status"] {
	case "closing":
		return actionApprovalOutcome{Status: "started", SessionID: s.ID}
	case "closed", "removed", "archived":
		return actionApprovalOutcome{Status: "applied", SessionID: s.ID}
	}
	return actionApprovalOutcome{Status: "unknown", Retryable: true}
}

func (a *App) reconcileSessionControlApproval(ctx context.Context, d AgentDecision, ap actionApproval) (actionApprovalOutcome, bool) {
	frozen, err := decodeFrozenApproval[frozenSessionControl](ap)
	if err != nil {
		return approvalFailure(err), true
	}
	s, found := a.sessions.Get(frozen.SessionID)
	if ap.Kind == approvalSessionClose && found && s.EndedAt != nil ||
		ap.Kind == approvalSessionRemove && !found {
		return actionApprovalOutcome{Status: "applied", SessionID: frozen.SessionID}, true
	}
	return actionApprovalOutcome{Status: "unknown", Retryable: true}, true
}

// hostedActionOf 报告会话是不是某条带代号、还没结束的行动的当前主持。
func (a *App) hostedActionOf(s Session) (AgentTask, bool) {
	if s.TaskID == "" {
		return AgentTask{}, false
	}
	t, ok := a.taskOf(s.TaskID)
	if !ok || t.EndedAt != nil || !t.hasCodename() || t.MainSessionID != s.ID {
		return AgentTask{}, false
	}
	return t, true
}
