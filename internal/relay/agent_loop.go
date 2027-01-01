package relay

import (
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/kit/jsonx"
	"github.com/lumenlanai/kite/kit/textx"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/notify"
	"github.com/lumenlanai/kite/wire"
)

// 智能体推进及其与用户决策的衔接。
//
// 三件事共用一份服务端状态，网页与 MCP 读写的是同一份：
//
//   - 持久待决项（AgentDecisionStore）：智能体问用户的事。a.reviews 仍是它在内存里的待决索引
//     （会话卡片、等待灯、会话工具的 waiting 都读它），权威状态在库里；结束态只迁一次（CAS）。
//   - 可等待事件（AgentEventLog + agentEventHub）：会话做完一轮 / 停下等人 / 结束、待决项被答复等。
//     wait_events 长轮询读它；会话属于某条委托任务时，同一件事再进委托事件流（session_event）。
//   - 通知（notify_user）：进通知中心并推锁屏，带会话归属、限频与去重。

// ── 会话视图上的派发归属 ─────────────────────────────────────────────────────

// sessionDispatcher 是「谁派的」的对外形状：只给名字与是不是会话，不给凭据标识。
type sessionDispatcher struct {
	// Key 是稳定的分组键：派它的会话就是会话号；派它的凭据是凭据号的单向摘要（同名凭据也分得开，
	// 又不把凭据号本身摆到界面数据里）。
	Key        string `json:"key"`
	SessionID  string `json:"sessionId,omitempty"`
	Credential bool   `json:"credential,omitempty"`
	Name       string `json:"name"`
}

func dispatcherCredentialKey(credentialID string) string {
	sum := sha256.Sum256([]byte("kite-dispatcher:" + credentialID))
	return "c:" + hex.EncodeToString(sum[:6])
}

// sessionNotice 是会话里的智能体最近一次给用户发的通知。
type sessionNotice = ext.SessionNotice

func (a *App) sessionRunning(sessionID string) bool {
	if sessionID == "" {
		return false
	}
	s, ok := a.sessions.Get(sessionID)
	return ok && s.Running
}

// decorateSessionView 现算视图派生字段（不入库）：派发者的名字。派它的会话查不到标题时只说「智能体」。
func (a *App) decorateSessionView(r *snapshotReads, s Session) Session {
	if r == nil {
		r = a.newSnapshotReads()
	}
	s = applySessionModelView(s)
	if conn, online := a.hub.DaemonConn(s.MachineID); online && !conn.sessionShellsCap {
		s.BackgroundShells = 0
	}
	s.StartRequestID = liveStartRequestID(s) // 过期的开对话请求编号不再带给网页
	s = a.decorateSessionSwitch(r, s)
	s.PermissionSwitch = a.permissionSwitchView(s.ID)
	s.PermissionControl = a.permissionControlView(s)
	s.Title = a.sessionDisplayTitleWith(r, s)
	s.LastStatus = a.lastStatusOf(s.ID)
	s.Watchlist = a.watchlistView(s.ID)
	switch {
	case s.DispatchedBySession != "":
		name := ""
		if parent, ok := a.sessions.Get(s.DispatchedBySession); ok {
			name = strings.TrimSpace(a.sessionDisplayTitleWith(r, parent))
		}
		s.DispatchedBy = &sessionDispatcher{Key: "s:" + s.DispatchedBySession, SessionID: s.DispatchedBySession, Name: name}
		s.NotifyDispatcher = a.dispatcherNoticeView(r, s)
	case s.DispatchedByCredential != "":
		s.DispatchedBy = &sessionDispatcher{Key: dispatcherCredentialKey(s.DispatchedByCredential), Credential: true, Name: a.agentCredentialName(s.Owner(), s.DispatchedByCredential)}
	}
	return a.decorateSessionTask(r, s)
}

// Owner 是会话所属账号（起会话的人）。
func (s Session) Owner() string { return s.StartedBy }

// agentCredentialName 取智能体凭据的显示名；查不到就不说。
func (a *App) agentCredentialName(owner, credentialID string) string {
	if a.agentAuth == nil || credentialID == "" {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	creds, err := a.agentAuth.listCredentials(ctx, owner)
	if err != nil {
		return ""
	}
	for _, c := range creds {
		if c.ID == credentialID {
			return strings.TrimSpace(c.Name)
		}
	}
	return ""
}

// dispatcherFromContext 按调用身份记下派发者：会话内智能体 → 那个会话；远程凭据 → 那枚凭据。
func dispatcherFromContext(ctx context.Context) (bySession, byCredential string) {
	c, ok := ctx.Value(sessionToolAgentKey{}).(agentCredential)
	if !ok || c.ID == "" {
		return "", ""
	}
	if sid, local := strings.CutPrefix(c.ID, "session:"); local {
		return sid, ""
	}
	return "", c.ID
}

func callerSessionOf(c agentCredential) string {
	sid, _ := strings.CutPrefix(c.ID, "session:")
	if sid == c.ID {
		return ""
	}
	return sid
}

// cleanGoal 把调用方给的目的收成一行、截断（展示给用户，不是指令）。
func cleanGoal(goal string) string {
	return textx.TruncRunes(strings.Join(strings.Fields(goal), " "), sessiontools.GoalMaxRunes)
}

// ── 待决项 ─────────────────────────────────────────────────────────────────

// decisionAsker 是「谁问的」：会话里的智能体，或一枚远程智能体凭据。
type decisionAsker = ext.DecisionAsker

// 待决项的种类：ask 是智能体的提问（agent_decisions），view 是智能体请用户看一眼的页面（agent_view_requests）。
const (
	decisionKindAsk            = "ask"
	decisionKindView           = "view"
	decisionKindMachineRemoval = "machine_removal"
	decisionKindMachineMerge   = "machine_merge"
)

// decisionViewPage 是 kind=view 的待决项独有的内容：用户要看的是哪台机器上的哪个端口、哪一页。
type decisionViewPage = ext.DecisionViewPage

// decisionView 是网页与 MCP 共用的待决项形状（网页契约）。
type decisionView = ext.DecisionView

// decisionSession 取卡上那个对话，只在卡主自己看得到它时才给。团队审批卡的卡主是审批人、对话是成员的：
// 对话的标题、目的和所在电脑都不能跟着卡到审批人那里。
func (a *App) decisionSession(owner, sessionID string) (Session, bool) {
	if sessionID == "" {
		return Session{}, false
	}
	s, ok := a.sessions.Get(sessionID)
	if !ok || s.Owner() != owner && !a.sessionVisibleToActor(owner, s) {
		return Session{}, false
	}
	return s, true
}

func (a *App) decisionViewOf(d AgentDecision) decisionView {
	sessionID := d.SessionID
	if _, bot := opsBotRunID(sessionID); bot {
		sessionID = "" // 自动化提的运维卡：来源由卡上的自动化与运行给出，不指向会话
	}
	v := decisionView{
		ID: d.ID, Kind: decisionKindAsk, Status: d.Status, Question: d.Question, Options: d.Options, Context: d.Context,
		Brief:     d.Brief,
		SessionID: sessionID, TaskID: d.TaskID, MachineID: d.MachineID, CreatedAt: d.CreatedAt, ExpiresAt: d.ExpiresAt,
	}
	if strings.HasPrefix(d.ID, "bk_") {
		v.Kind = "bot_result"
	}
	if isFlowRunRef(d.ID) {
		v.Kind = decisionKindFlowRun
	}
	if json.Valid([]byte(d.Context)) {
		switch {
		case strings.HasPrefix(d.ID, customAgentDecisionPrefix):
			var custom customAgentDecisionContext
			if json.Unmarshal([]byte(d.Context), &custom) == nil {
				v.Kind = decisionKindCustomAgent
				v.CustomAgent, _ = json.Marshal(custom.Payload)
				v.Context = ""
			}
		case strings.HasPrefix(d.ID, "os_"):
			v.Kind = decisionKindOpsSwitch
			v.OpsSwitch = json.RawMessage(d.Context)
			v.Context = ""
		case isOpsDecision(d.ID):
			var ops wire.OpsCallView
			if json.Unmarshal([]byte(d.Context), &ops) == nil && ops.CallID != "" {
				if ops.Kind == "call" && d.Status != decisionPending && a.opsEnabled() {
					ctx, cancel := context.WithTimeout(context.Background(), time.Second)
					if latest, err := a.opsCalls().get(ctx, ops.CallID); err == nil {
						ops.Status, ops.Code, ops.SettledBy = latest.Status, latest.Code, latest.DecidedBy
					}
					cancel()
				}
				v.Kind, v.OpsCall, v.Context = "ops_call", &ops, ""
			}
		case isPermissionAskRef(d.ID):
			v.Kind = decisionKindPermissionSwitch // Context 原样给网页写卡
		case strings.HasPrefix(d.ID, "qf_"):
			v.Kind = "machine_quota"
			v.MachineQuota = json.RawMessage(d.Context)
			v.Context = ""
		case strings.HasPrefix(d.ID, "sv_"):
			v.Kind = decisionKindServerAccess
			v.ServerAccess = json.RawMessage(d.Context)
			v.Context = ""
		case strings.HasPrefix(d.ID, "mr_"):
			v.Kind = decisionKindMachineRemoval
			v.MachineRemoval = json.RawMessage(d.Context)
			v.Context = ""
		case strings.HasPrefix(d.ID, "mg_"):
			v.Kind = decisionKindMachineMerge
			v.MachineMerge = json.RawMessage(d.Context)
			v.Context = ""
		case strings.HasPrefix(d.ID, dossierExpandPrefix):
			if ask := dossierExpandAsk(d); ask != nil {
				v.Kind, v.DossierExpand, v.Context = decisionKindDossierExpand, ask, ""
			}
		default:
			for _, family := range a.decisionFamilies {
				if strings.HasPrefix(d.ID, family.Prefix) {
					v.Kind, v.ExtraField, v.ExtraContext, v.Context = family.Family, family.ContextField, json.RawMessage(d.Context), ""
					if family.Project != nil {
						if projected := family.Project(ext.AgentDecision(d)); len(projected) > 0 {
							v.ExtraContext = projected
							// 插件在自己那一段投影里写 webEntry:false 的，提到卡上。
							var mark struct {
								WebEntry *bool `json:"webEntry"`
							}
							if json.Unmarshal(projected, &mark) == nil && mark.WebEntry != nil && !*mark.WebEntry {
								v.WebEntry = mark.WebEntry
							}
						}
					}
					break
				}
			}
		}
	}
	if d.AskerCredential != "" {
		v.Asker = decisionAsker{Kind: "agent", Name: d.AskerName}
	} else {
		v.Asker = decisionAsker{Kind: "session", Name: d.AskerName}
	}
	if s, ok := a.decisionSession(d.Owner, sessionID); ok {
		s = a.withDisplayTitle(s)
		v.SessionTitle = strings.TrimSpace(s.Title)
		v.Goal = s.Goal
		// 会话里的智能体发问：用会话**此刻**的名字（发问时多半还是默认名，之后才起了正式名字）。
		if d.AskerCredential == "" {
			if label := attentionSessionLabel(s); label != "" {
				v.Asker.Name = label
			}
		}
		if v.Asker.Name == "" {
			v.Asker.Name = v.SessionTitle
		}
	}
	if v.DossierExpand != nil && d.AskerCredential == "" {
		v.Asker.Name = ""
	}
	switch d.Status {
	case decisionAnswered:
		v.Answer, v.AnsweredAt, v.AnsweredBy = d.Answer, d.ResolvedAt, d.ResolvedBy
		if d.Brief != nil && d.Answer == normalizeBriefAnswer(d.Brief, "brief.accept") {
			v.AnswerCode = "brief.accept"
		}
	case decisionWithdrawn:
		v.WithdrawnBy = withdrawnByView(d.ResolvedBy)
	}
	v.DeliveryAttempts, v.Undeliverable = d.DeliveryAttempts, d.Undeliverable
	v.Approval = a.approvalViewOf(d.ID)
	if set, ok := relayChoiceFamily(d, a.decisionFamilies...); ok {
		fillChoiceView(&v, set, d.Status, d.Answer, d.Options)
	}
	if isMCPChangeRef(d.ID) {
		fillMCPChangeView(&v, d)
	}
	a.markWebEntry(&v)
	return v
}

// broadcastDecision 把待决项的新状态推给这个账号所有在线网页（网页重连后自行 GET 纠偏）。
// 运行确认卡只推给本人的网页连接：手机应用与其它委托票的连接都不收。
func (a *App) broadcastDecision(owner string, d AgentDecision) {
	if a.hub == nil || owner == "" {
		return
	}
	f, err := wire.NewFrame(wire.TypeDecisionUpdated, a.decisionViewOf(d))
	if err != nil {
		return
	}
	a.hub.BroadcastFilteredConn(f, func(c *wsConn) bool {
		if isFlowRunRef(d.ID) && !c.userWeb {
			return false
		}
		return c.actor == owner || isDevEscapeActor(owner)
	})
	a.announceAppEvent(owner, "decision", d.ID)
}

// decisionInjectText 是送回发问会话的那条输入：给智能体看的，带来源标注。正文只写结论，待决项编号放在 Refs 里；
// 要核实这是用户本人的答复，就在 get_notice_refs 的清单里找这一条（来源是 decision）。
func decisionInjectText(loc agenttext.Locale, d AgentDecision, extensions ...relayChoiceSet) noticeText {
	if isProposalRef(d.ID) {
		return proposalNoticeText(loc, d, false)
	}
	return decisionNoticeText(loc, d, agenttext.T(loc, "answer.decision.who.asker", nil), false, extensions...)
}

// decisionNoticeText 是 decisionInjectText / decisionForwardText 共用的正文：who 说是谁发起的待决项，
// prevHost 说明这是对前任主持提问的答复（开头与正文都按这个口径出）。
func decisionNoticeText(loc agenttext.Locale, d AgentDecision, who string, prevHost bool, extensions ...relayChoiceSet) noticeText {
	q := textx.TruncRunes(strings.Join(strings.Fields(d.Question), " "), 80)
	ref := wire.NoticeRef{Kind: wire.NoticeRefDecision, ID: d.ID, Label: noticeLabel(textx.TruncRunes(q, 24))}
	var body string
	switch d.Status {
	case decisionAnswered:
		prefixKey := "answer.prefix.user"
		if prevHost {
			prefixKey = "answer.prefix.user_prev_host_question"
		}
		answer := squashBlankLines(strings.TrimSpace(d.Answer))
		// relay 自拟的卡按收件语言写选项名：库里存的是中文原文，不能原样丢进英文对话。
		if code, ok := relayChoiceOf(d, extensions...); ok {
			answer = agenttext.T(loc, "choice."+code, nil)
		}
		body = agenttext.T(loc, "answer.decision.answered", agenttext.P{
			"prefix":   agenttext.T(loc, prefixKey, nil),
			"who":      who,
			"question": q,
			"answer":   answer,
		})
	case decisionExpired:
		body = agenttext.T(loc, "answer.decision.expired", agenttext.P{
			"prefix":   agenttext.T(loc, "answer.prefix.relay", nil),
			"who":      who,
			"question": q,
		})
	case decisionWithdrawn:
		body = agenttext.T(loc, "answer.decision.withdrawn", agenttext.P{
			"prefix":   agenttext.T(loc, "answer.prefix.relay", nil),
			"who":      who,
			"question": q,
		})
	default:
		return noticeText{}
	}
	return noticeText{Body: body, Refs: []wire.NoticeRef{ref}}
}

// finishDecision 把一条待决项迁到结束态并做完全部后续：出内存索引、推网页、记事件、送回发问会话、审计。
// changed=false 表示它早就结束了（只认第一个答复）。
func (a *App) finishDecision(ctx context.Context, owner, id, status, answer, by, via string) (AgentDecision, bool, error) {
	// 归一是落库前的纯函数：封闭卡把码换成库里存的原文，自由文字当场拒绝、什么都不写。
	// 拿锁前算好；不是这五类卡的待决项原样通过，行为不变。
	if status == decisionAnswered {
		var current AgentDecision
		if cur, found, err := a.decisions.GetDecision(ctx, owner, id); err == nil && found {
			current = cur
			stored, nerr := normalizeRelayChoice(current, normalizeBriefAnswer(current.Brief, answer), a.decisionFamilies...)
			if nerr != nil {
				return current, false, nerr
			}
			answer = stored
		}
	}
	var d AgentDecision
	var changed bool
	var err error
	if a.decisionHooks().DecisionRoute(id) == decisionRouteContainer && status == decisionAnswered {
		d, changed, err = a.decisionHooks().ResolveContainerDecision(ctx, owner, id, status, answer, by, via)
	} else {
		d, changed, err = a.decisions.ResolveDecision(ctx, owner, id, status, answer, by, via, time.Now())
	}
	if err != nil || !changed {
		return d, changed, err
	}
	a.reviews.Resolve(id)
	resolvedStatus := status
	if status == decisionAnswered {
		resolvedStatus = wire.ReviewStatusAnswered
	}
	if _, bot := opsBotRunID(d.SessionID); d.SessionID != "" && !bot {
		a.streamToWeb(d.SessionID, wire.TypeReviewResolved, wire.ReviewResolved{
			ReqID: d.ID, SessionID: d.SessionID, Status: resolvedStatus, Answer: d.Answer,
		})
	}
	a.broadcastDecision(owner, d)
	a.broadcastFleet()
	if isApprovalRef(d.ID) && !d.selfWithdrawn() {
		a.emitDecisionEvent(owner, d, decisionEventKind(status))
	}
	a.settleApprovalDecision(ctx, d)
	a.settleCustomAgentDecision(ctx, d)
	if !a.settleSSHServerAccessDecision(ctx, d) {
		a.decisionHooks().SettleServerAccessDecision(ctx, d)
	}
	// 请用户放弃一条达成条件的决策卡：用户本人答了「放弃这条」才落成 dropped。
	a.settleCriterionDropDecision(ctx, d)
	if err := a.settleIntakeDeclineDecision(ctx, d); err != nil {
		a.log.Warn("插单拒收卡结算失败", zap.String("decision", d.ID), zap.Error(err))
	}
	// 挂着这张卡的「等你」待办跟着收尾（答复 → 完成，撤下 / 到期 → 放弃）。
	a.settleTodosForDecision(ctx, owner, d)
	// 发问的会话自己撤下的不提醒、也不唤醒 wait_events：事件这里不记，送达由各入口按已落库的
	// resolved_by 抑制（deliverDecisionToAsker / deliverDecisionDirect / forwardDecisionToMain / 补送清扫）。
	if !d.selfWithdrawn() {
		if !isApprovalRef(d.ID) {
			a.emitDecisionEvent(owner, d, decisionEventKind(status))
		}
		a.deliverDecisionToAsker(d)
	}
	a.audit.Log(AuditEntry{
		Kind: AuditReviewResolve, Actor: owner, MachineID: d.MachineID, SessionID: d.SessionID, Target: d.ID,
		Result: status, Detail: "by=" + by + " via=" + via,
	})
	return d, true, nil
}

func decisionEventKind(status string) string {
	switch status {
	case decisionAnswered:
		return sessiontools.EventDecisionAnswered
	case decisionExpired:
		return sessiontools.EventDecisionExpired
	case decisionWithdrawn:
		return sessiontools.EventDecisionWithdrawn
	default:
		return ""
	}
}

// deliverDecisionToAsker 把结束的待决项送回发问的会话：
//   - 远程凭据发问：没有会话可送，对方凭 get_decision 取；
//   - 老 daemon（非持久）只在答复时回帧——它不认 expired / withdrawn，也一直在自己的等待窗里；
//   - 持久待决项：答复作为一条带来源标注的输入送进会话（daemon 送完回 review.delivered）。
func (a *App) deliverDecisionToAsker(d AgentDecision) {
	if d.selfWithdrawn() {
		return
	}
	// 代号行动：发问的会话不一定还是主对话了（前任 / 主持已经没了），答复交给此刻的主对话，没人主持就先挂着（牵线 J2）。
	if a.routeTaskDecision(d) {
		return
	}
	a.deliverDecisionDirect(d)
}

// deliverDecisionDirect 是原来的送法：答复送回发问的那个会话。
func (a *App) deliverDecisionDirect(d AgentDecision) {
	if d.selfWithdrawn() { // 发问方自己撤下的：任何送达入口（含补送、对账）都不再提醒
		return
	}
	if d.AskerCredential != "" || d.SessionID == "" {
		return
	}
	if call, ops, retry := a.opsOutcomeDue(d); ops {
		if call != nil {
			a.deliverOpsOutcome(d, *call)
		}
		a.noteDecisionDeliveryAttempt(d, "", retry)
		return
	}
	if d.MachineID == "" {
		return
	}
	if !d.Persistent && d.Status != decisionAnswered {
		return
	}
	out := wire.ReviewAnswer{ReqID: d.ID, SessionID: d.SessionID, Answer: d.Answer}
	if d.Persistent {
		out.Status = d.Status
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		// 事件唤醒后，等待者可能已经记账并离开；补送清扫也可能拿的是记账前的快照。
		current, found, err := a.decisions.GetDecision(ctx, d.Owner, d.ID)
		if err != nil {
			a.log.Warn("decision delivery status unavailable", zap.String("decision", d.ID), zap.Error(err))
		}
		if !found || current.DeliveredVia != wire.ReviewDeliveredWaiter {
			loc := a.agentLocaleOf(d.SessionID)
			text := decisionInjectText(loc, d, a.decisionFamilies...).join(a.approvalNote(loc, d))
			// 用户本人的答复当场写进终端、交给它自己排队，不等发问的这一轮结束（用户 2026-11-06）。
			if _, err := a.queueNoticeDelivery(ctx, d.Owner, d.SessionID, "decision:"+d.ID, text, "decision", noticeSourceDecision, deliveryOpts{WhenBusy: "interject"}); err != nil {
				a.log.Warn("decision delivery rejected", zap.String("decision", d.ID), zap.Error(err))
				a.noteDecisionDeliveryAttempt(d, d.MachineID, err)
			}
		}
		cancel()
	}
	if f, err := wire.NewFrame(wire.TypeReviewResponse, out); err == nil {
		a.routeToDaemon(d.MachineID, f)
	}
}

// noteDecisionDelivered 记 daemon 回的送达回执（review.delivered）。
func (a *App) noteDecisionDelivered(machineID string, ev wire.ReviewDelivered) {
	owner, owned, err := lookupMachineOwner(a.authn, machineID)
	if err != nil || !owned {
		return
	}
	d, found, err := a.decisions.GetDecision(context.Background(), owner, ev.ReqID)
	if err != nil || !found || d.MachineID != machineID || d.SessionID != ev.SessionID {
		return
	}
	via := ev.Via
	switch via {
	case wire.ReviewDeliveredWaiter, wire.ReviewDeliveredInject, wire.ReviewDeliveredNone:
	default:
		return
	}
	_ = a.decisions.MarkDecisionDelivered(context.Background(), owner, d.ID, via, time.Now())
	a.audit.Log(AuditEntry{
		Kind: AuditReviewResolve, Actor: owner, MachineID: machineID, SessionID: d.SessionID, Target: d.ID,
		Result: "delivered", Detail: "via=" + via + " reason=" + textx.TruncForAudit(ev.Reason),
	})
}

// restorePendingDecisions 在 relay 启动时把库里仍在等的待决项放回内存索引：会话卡片、等待灯与
// 「等你决定」都从这里读，重启不能让它们消失（F13：持久待决项跨重启不丢）。
func (a *App) restorePendingDecisions(ctx context.Context) {
	list, err := a.decisions.ListPendingDecisions(ctx, 10000)
	if err != nil {
		a.log.Warn("relay: 恢复待决项失败（库里的待决项不受影响，下次启动重试）", zap.Error(err))
		return
	}
	for _, d := range list {
		if isPermissionAskRef(d.ID) || isFlowRunRef(d.ID) {
			continue // 不是对话里的提问卡：只在「等你决定」里处理
		}
		agent := ""
		if s, ok := a.sessions.Get(d.SessionID); ok {
			agent = s.Agent
		}
		req := wire.ReviewRequest{
			ReqID: d.ID, MachineID: d.MachineID, SessionID: d.SessionID, Question: d.Question,
			Options: d.Options, Context: d.Context, Persistent: true, ExpiresAt: d.ExpiresAt,
		}
		created := d.CreatedAt
		req.CreatedAt = &created
		a.reviews.AddRestored(req, agent, d.ExpiresAt)
	}
	if len(list) > 0 {
		a.log.Info("relay: 已恢复待决项", zap.Int("count", len(list)))
	}
}

// runDecisionSweeper 把到了期限仍没有答复的待决项记为 expired（不是拒绝）。
func (a *App) runDecisionSweeper(ctx context.Context) {
	go a.resealUnsettledSeals(ctx)
	a.startSAJobs(ctx, "decisions.expiry", "views.expiry", "proposals.expiry", "action.approvals.reconcile", "action.reservations.reconcile", "action.dependencies.reconcile", "agent.events.retention", "action.members.waiting_host")
}

func (a *App) sweepDueDecisions(ctx context.Context, now time.Time) {
	due, err := a.decisions.DueDecisions(ctx, now, 200)
	if err != nil {
		a.log.Warn("relay: 查询到期待决项失败", zap.Error(err))
		return
	}
	for _, d := range due {
		if _, _, err := a.finishDecision(ctx, d.Owner, d.ID, decisionExpired, "", decisionByRelay, "deadline"); err != nil {
			a.log.Warn("relay: 待决项到期落定失败", zap.String("decision", d.ID), zap.Error(err))
		}
	}
}

// ── 事件 ───────────────────────────────────────────────────────────────────

// agentEventWaiter 是一次正在等的单条待决项（request_review 带 wait_seconds 时的同步等待）。
// 智能体挂等待事件的工具已经下线：成员与协理路的进展一律由云鸢推送进收件对话。
type agentEventWaiter struct {
	owner string
	kick  chan struct{}
}

// agentEventHub 登记正在等待决项的调用，事件落库后按账号唤醒。
type agentEventHub struct {
	mu      sync.Mutex
	waiters map[*agentEventWaiter]struct{}
}

func newAgentEventHub() *agentEventHub {
	return &agentEventHub{waiters: make(map[*agentEventWaiter]struct{})}
}

func (h *agentEventHub) add(w *agentEventWaiter) {
	h.mu.Lock()
	h.waiters[w] = struct{}{}
	h.mu.Unlock()
}

func (h *agentEventHub) remove(w *agentEventWaiter) {
	h.mu.Lock()
	delete(h.waiters, w)
	h.mu.Unlock()
}

func (h *agentEventHub) notify(owner string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for w := range h.waiters {
		if w.owner == owner {
			select {
			case w.kick <- struct{}{}:
			default:
			}
		}
	}
}

// emitLoopEvent 落一条可等待事件并唤醒等待方；会话属于某条委托任务时同一件事再进委托事件流。
func (a *App) emitLoopEvent(owner, kind string, sess *Session, decisionID, askerCredential string, detail map[string]any, dedupe string) {
	_ = a.storeLoopEvent(owner, kind, sess, decisionID, askerCredential, detail, dedupe)
}

func (a *App) storeLoopEvent(owner, kind string, sess *Session, decisionID, askerCredential string, detail map[string]any, dedupe string) error {
	return a.storeLoopEventContext(context.Background(), owner, kind, sess, decisionID, askerCredential, detail, dedupe)
}
func (a *App) storeLoopEventContext(parent context.Context, owner, kind string, sess *Session, decisionID, askerCredential string, detail map[string]any, dedupe string) error {
	if owner == "" || a.agentEvents == nil {
		return nil
	}
	ev := AgentEvent{Owner: owner, Kind: kind, DecisionID: decisionID, AskerCredential: askerCredential}
	if sess != nil {
		ev.SessionID = sess.ID
		ev.DispatcherSession, ev.DispatcherCredential = sess.DispatchedBySession, sess.DispatchedByCredential
		if detail == nil {
			detail = map[string]any{}
		}
		if title := strings.TrimSpace(a.sessionDisplayTitle(*sess)); title != "" {
			detail["title"] = title
		}
		if sess.Goal != "" {
			detail["goal"] = sess.Goal
		}
		detail["taskId"] = sess.TaskID
		if kind != sessiontools.EventAgentKeyState || detail["machineId"] == nil {
			detail["machineId"] = sess.MachineID
		}
	}
	if detail == nil {
		detail = map[string]any{}
	}
	detail["sourceEventId"] = memberEventSource(kind, ev.SessionID, dedupe)
	// 派发事件协议 v1：每条事件落库时就带上版本、语义层与严重度（一轮结束的判定只有此刻知道全貌）。
	class, severity := sessiontools.ClassifyEvent(kind, detail)
	detail["v"], detail["severity"] = sessiontools.EventVersion, severity
	if kind != sessiontools.EventSessionStalledByModel {
		detail["class"] = class
	}
	payload, err := json.Marshal(detail)
	if err != nil {
		return err
	}
	ev.Payload = payload
	if sess != nil && sess.Purpose == wire.SessionPurposeAutomation {
		a.botACPOnSessionEvent(owner, ev)
		return nil
	}
	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	defer cancel()
	recorded, ok, err := a.agentEvents.AppendAgentEvent(ctx, ev, dedupe)
	if err != nil {
		a.log.Warn("relay: 记录事件失败", zap.String("kind", kind), zap.Error(err))
		return err
	}
	if !ok {
		return nil
	}
	if sess != nil && kind == sessiontools.EventSubmissionRequested && sess.Phase == wire.PhaseTurnRunning {
		a.declared.coverWithSubmission(sess.ID, sess.PhaseGeneration, "event:"+strconv.FormatUint(recorded.Cursor, 10))
	}
	a.agentEventWaiters.notify(owner)
	a.wakeBots()
	if sess != nil {
		if usesMemberNoticeQueue(recorded, detail) && a.memberEventRecipient(*sess, recorded) != "" {
			a.wakeMemberNoticeCollector(owner)
		}
		a.observeMemberFollowup(owner, *sess, recorded, detail)
	}
	return nil
}

func (a *App) emitDecisionEvent(owner string, d AgentDecision, kind string, outcome ...actionApprovalOutcome) {
	detail := map[string]any{"status": d.Status, "question": textx.TruncRunes(d.Question, 200)}
	key := kind + ":" + d.ID
	if kind == sessiontools.EventDecisionSettled {
		if len(outcome) != 1 {
			return
		}
		detail["outcome"] = outcome[0]
		if approvalCanRetry(&outcome[0]) {
			detail["hint"] = approvalRetryHint()
		}
		key += ":" + strconv.Itoa(outcome[0].Attempt)
	}
	if d.Status == decisionAnswered {
		detail["answer"] = d.Answer
		detail["answeredBy"] = d.ResolvedBy
	}
	var sess *Session
	if _, bot := opsBotRunID(d.SessionID); bot {
		// 自动化提的运维卡：会话号位上是运行号，不是会话，按账号级事件记。
		a.emitLoopEvent(owner, kind, nil, d.ID, d.AskerCredential, detail, key)
		return
	}
	if s, ok := a.decisionSession(owner, d.SessionID); ok {
		sess = &s
	}
	if sess == nil && d.SessionID != "" {
		// 发问会话已不在内存里，或收事件的人看不到它：只按会话号记，不带标题、目的与派发者。
		sess = &Session{ID: d.SessionID}
	}
	a.emitLoopEvent(owner, kind, sess, d.ID, d.AskerCredential, detail, key)
}

// noteLoopSessionWaiting / Idle / Ended 是会话侧三个事件的落点（见 app.go / terminal_event_worker.go 的调用处）。
func (a *App) noteLoopSessionWaiting(sess Session, reason string, blocked ...wire.SessionBlocked) {
	owner := a.loopOwnerOf(sess)
	if owner == "" {
		return
	}
	detail := map[string]any{"reason": reason}
	if len(blocked) > 0 {
		detail["source"] = blocked[0].Source
		detail["prompt"] = textx.SanitizeForNotify(blocked[0].Detail, 500)
	}
	if menu, ok := a.currentSessionMenu(sess.ID); ok {
		detail["menuId"] = menu.MenuID
		detail["options"] = menu.Options
		detail["ownerOnly"] = a.menuOwnerOnly(sess.MachineID, menu)
		detail["prompt"] = textx.SanitizeForNotify(menu.Prompt, 500)
		detail["kind"] = "menu"
	}
	a.emitLoopEvent(owner, sessiontools.EventSessionWaiting, &sess, "", "", detail, "")
}

// storeLoopSessionIdle 落「一轮结束」（派发事件协议 v1 的判定顺序）：本轮已声明过非进展状态 → 仍记
// session.idle 但降为例行（声明本身已按它的层级送达）；Stop 载荷里还有在跑的后台工作 → session.background；
// 否则 → session.idle（它停下了）。
func (a *App) storeLoopSessionIdle(sess Session, generation, message string, background ...wire.BackgroundTask) error {
	owner := a.loopOwnerOf(sess)
	if owner == "" {
		return nil
	}
	detail := map[string]any{}
	if summary := textx.SanitizeForNotify(message, notifySummaryRunes); summary != "" {
		detail["text"] = summary
	}
	dedupe := ""
	if generation != "" {
		dedupe = "idle:" + sess.ID + ":" + generation
		detail["generation"] = generation // 送前复核凭它认出「成员已经开始了新的一轮」
	}
	kind := sessiontools.EventSessionIdle
	running := []map[string]any{}
	// 云鸢托管的等待项（观察、待叫醒、定时器）和成员自己的后台任务一样，算「这一轮结束但还有事在等」。
	background = append(append([]wire.BackgroundTask(nil), background...), a.holdsSummary(sess.ID)...)
	for _, task := range background {
		if task.Status != "" && task.Status != "running" && task.Status != "pending" {
			continue
		}
		if len(running) < 10 {
			running = append(running, map[string]any{"type": textx.TruncRunes(task.Type, 24), "status": task.Status, "description": textx.SanitizeForNotify(task.Description, 80)})
		}
	}
	if declared, ok := a.takeDeclaredStatus(sess.ID); ok {
		detail["class"], detail["severity"] = sessiontools.ClassRoutine, sessiontools.SeverityInfo
		detail["coveredBy"] = declared
	} else if len(running) > 0 {
		kind = sessiontools.EventSessionBackground
		detail["background"] = running
	}
	if kind == sessiontools.EventSessionBackground && dedupe != "" {
		dedupe = "background:" + sess.ID + ":" + generation
	}
	return a.storeLoopEvent(owner, kind, &sess, "", "", detail, dedupe)
}

func (a *App) noteLoopSessionEnded(sess Session) {
	_ = a.storeLoopSessionEnded(sess)
}
func (a *App) storeLoopSessionEnded(sess Session) error {
	a.forgetCloseSettle(sess.ID)
	if err := a.dropModelStop(context.Background(), sess); err != nil {
		return err
	}
	owner := a.loopOwnerOf(sess)
	if owner == "" {
		return nil
	}
	dedupe := "ended:" + sess.ID
	if sess.EndedAt != nil {
		dedupe += ":" + strconv.FormatInt(sess.EndedAt.UnixNano(), 10)
	}
	detail := map[string]any{"reason": sess.Code}
	selfClosed := a.closedByOwnDispatcher(sess)
	if selfClosed {
		markEndedByDispatcher(detail)
	}
	if err := a.storeLoopEvent(owner, sessiontools.EventSessionEnded, &sess, "", "", detail, dedupe); err != nil {
		return err
	}
	if selfClosed {
		a.closeIntents.forget(sess.ID)
	}
	return nil
}

// loopOwnerOf 取会话所属账号：机器 owner（与评审答复的守门同一口径）。
func (a *App) loopOwnerOf(sess Session) string {
	if sess.MachineID == "" {
		return ""
	}
	owner, owned, err := lookupMachineOwner(a.authn, sess.MachineID)
	if err != nil || !owned {
		return ""
	}
	return owner
}

// ── 通知限频 ─────────────────────────────────────────────────────────────

// agentNoticeLimiter 是 notify_user 的限频与去重（仅内存：限频不需要跨重启）。
type agentNoticeLimiter struct {
	mu      sync.Mutex
	now     func() time.Time
	lastBy  map[string]time.Time   // scope|kind → 上次推送时刻
	seen    map[string]time.Time   // scope|内容摘要 → 上次推送时刻
	perHour map[string][]time.Time // owner → 最近一小时的推送时刻
}

const (
	noticeDedupeWindow   = 30 * time.Minute
	noticeProgressGap    = 5 * time.Minute
	noticeFinalGap       = time.Minute
	noticeAccountPerHour = 30
)

func newAgentNoticeLimiter() *agentNoticeLimiter {
	return &agentNoticeLimiter{now: time.Now, lastBy: map[string]time.Time{}, seen: map[string]time.Time{}, perHour: map[string][]time.Time{}}
}

// allow 判定这一条能不能发；不能时给出多久之后可以再发。通过即记账。
func (l *agentNoticeLimiter) allow(owner, scope, kind, text string) (bool, time.Duration, string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	sum := sha256.Sum256([]byte(kind + "\x00" + strings.Join(strings.Fields(text), " ")))
	digest := scope + "|" + hex.EncodeToString(sum[:8])
	if at, ok := l.seen[digest]; ok && now.Sub(at) < noticeDedupeWindow {
		return false, noticeDedupeWindow - now.Sub(at), "duplicate"
	}
	gap := noticeFinalGap
	if kind == sessiontools.NotifyKindProgress {
		gap = noticeProgressGap
	}
	kindKey := scope + "|" + kind
	if at, ok := l.lastBy[kindKey]; ok && now.Sub(at) < gap {
		return false, gap - now.Sub(at), "too_frequent"
	}
	recent := l.perHour[owner][:0]
	for _, at := range l.perHour[owner] {
		if now.Sub(at) < time.Hour {
			recent = append(recent, at)
		}
	}
	if len(recent) >= noticeAccountPerHour {
		l.perHour[owner] = recent
		return false, time.Hour - now.Sub(recent[0]), "account_limit"
	}
	l.perHour[owner] = append(recent, now)
	l.lastBy[kindKey] = now
	l.seen[digest] = now
	// 顺手剪掉过期的去重键，表不随时间无限长。
	if len(l.seen) > 4096 {
		for k, at := range l.seen {
			if now.Sub(at) >= noticeDedupeWindow {
				delete(l.seen, k)
			}
		}
	}
	return true, 0, ""
}

// ── 工具 ───────────────────────────────────────────────────────────────────

func isLoopTool(name string) bool { return sessiontools.LoopMethod(name) != "" }

// agentLoopTool 处理五个闭环工具。c 是调用身份：远程凭据，或「会话里的智能体」（localSessionAgent）。
func (a *App) agentLoopTool(ctx context.Context, c agentCredential, name string, raw json.RawMessage) (any, error) {
	if err := a.checkConsentDecisionScope(ctx, c, name, raw); err != nil {
		return nil, err
	}
	if sessiontools.IsAgentKey(name) {
		return a.agentKeyMCP(ctx, c, name, raw)
	}
	if sessiontools.IsDossier(name) {
		return a.agentDossierTool(ctx, c, name, raw)
	}
	if sessiontools.IsRule(name) {
		return a.agentRuleTool(ctx, c, name, raw)
	}
	if sessiontools.IsWatch(name) {
		return a.agentWatchTool(ctx, c, name, raw)
	}
	switch name {
	case sessiontools.ListActionOptions, sessiontools.StartCompanion, sessiontools.RefreshModelOptions,
		sessiontools.GetDispatchPolicy, sessiontools.UpdateDispatchPolicy,
		sessiontools.GrantActionDispatch, sessiontools.RevokeActionGrant, sessiontools.SetActionConcurrency,
		sessiontools.GetActionDefaults, sessiontools.SetActionDefaults,
		sessiontools.GetUIPreferences, sessiontools.SetUIPreferences:
		return a.agentActionCreateTool(ctx, c, name, raw)
	case sessiontools.SetMemberEvents:
		return a.agentSetMemberEvents(ctx, c, raw)
	case sessiontools.SetDispatchNotify:
		return a.agentSetDispatchNotify(ctx, c, raw)
	case sessiontools.ReportStatus:
		return a.agentReportStatus(ctx, c, raw)
	case sessiontools.ListMemberEvents:
		return a.agentListMemberEvents(ctx, c, raw)
	case sessiontools.HandoffTask:
		return a.agentHandoffTool(ctx, c, raw)
	case sessiontools.EndAction:
		return a.agentEndActionTool(ctx, c, raw)
	case sessiontools.RetryDecision:
		return a.retryDecisionMCP(ctx, c, raw)
	case sessiontools.ReadReviewImage:
		return a.reviewToolReadImage(ctx, c, raw)
	case sessiontools.GetDecision:
		var p struct {
			DecisionID string `json:"decisionId"`
		}
		if jsonx.DecodeStrict(raw, &p) != nil || p.DecisionID == "" || len(p.DecisionID) > 160 {
			return nil, errors.New("invalid_arguments")
		}
		if isStorageDecision(p.DecisionID) {
			if err := a.storageReady(); err != nil {
				return nil, err
			}
			t, err := a.storage.getStorageCleanup(ctx, c.Owner, p.DecisionID)
			if err != nil {
				return nil, err
			}
			return storageDecisionToolValue(t), nil
		}
		if isViewRef(p.DecisionID) {
			return a.viewToolGet(ctx, c, p.DecisionID)
		}
		if isProposalRef(p.DecisionID) {
			return a.proposalToolGet(ctx, c, p.DecisionID)
		}
		if a.decisionHooks().DecisionRoute(p.DecisionID) == decisionRouteAgentKey {
			return a.agentKeyToolGet(ctx, c, p.DecisionID)
		}
		if a.decisionHooks().DecisionRoute(p.DecisionID) == decisionKindSecret {
			return a.secretDecisionTools().SecretToolGet(ctx, ext.AgentCaller(c), p.DecisionID)
		}
		if isActionAskRef(p.DecisionID) {
			return a.actionAskToolGet(ctx, c, p.DecisionID)
		}
		if isWorkflowDecisionRef(p.DecisionID) {
			return a.workflowToolGet(ctx, c, p.DecisionID)
		}
		if isAccessRef(p.DecisionID) {
			return a.accessToolGet(c, p.DecisionID)
		}
		d, err := a.decisionVisibleTo(ctx, c, p.DecisionID)
		if err != nil {
			return nil, err
		}
		return a.decisionToolView(d), nil
	case sessiontools.ListDecisions:
		var p struct {
			Status string `json:"status"`
			Kind   string `json:"kind"`
			Limit  int    `json:"limit"`
			Cursor string `json:"cursor"`
		}
		if jsonx.DecodeStrict(raw, &p) != nil || (p.Status != "" && p.Status != "pending" && p.Status != "all") ||
			(p.Kind != "" && !a.validDecisionKind(p.Kind)) || p.Limit < 0 || p.Limit > 100 {
			return nil, errors.New("invalid_arguments")
		}
		limit := p.Limit
		if limit == 0 {
			limit = 50
		}
		if p.Cursor != "" && p.Kind != decisionKindSecret {
			return nil, errors.New("invalid_arguments")
		}
		if p.Kind == decisionKindSecret {
			return a.secretDecisionTools().SecretDecisionToolPage(ctx, ext.AgentCaller(c), p.Status != "all", limit, p.Cursor)
		}
		out := []map[string]any{}
		var unavailableSources []string
		if (p.Kind == decisionKindAcceptancePlan || p.Kind == "all") && externalToolAllowed(c) {
			plans, err := a.listAcceptancePlans(ctx, c.Owner)
			if err == nil {
				for _, view := range acceptancePlanViews(plans, a.textOverlay.Unit("eco.rt.decision.acceptance_asker", nil)) {
					out = append(out, decisionViewToolMap(view))
				}
			} else {
				unavailableSources = append(unavailableSources, "flicker")
			}
		}
		if a.projectsSource().CreationConfirmationsEnabled() && (p.Kind == decisionKindCreateConfirm || p.Kind == "all") && externalToolAllowed(c) {
			items, err := a.projectsSource().CreationConfirmations(ctx, c.Owner, "create_inbox")
			if err == nil {
				for _, view := range createConfirmViews(items, a.textOverlay.Unit("eco.rt.decision.create_asker", nil)) {
					out = append(out, decisionViewToolMap(view))
				}
			} else {
				unavailableSources = append(unavailableSources, "lumi")
			}
		}
		// 提问、移除电脑、合并电脑同在一张表里，按 kind 分开（省略 kind 时与此前一样整张表都列）。
		if p.Kind == "" || p.Kind == decisionKindAsk || p.Kind == decisionKindMachineRemoval || p.Kind == decisionKindMachineMerge || p.Kind == decisionKindMCPChange || p.Kind == decisionKindSkillChange || p.Kind == decisionKindDossierExpand || p.Kind == decisionKindPermissionSwitch || p.Kind == "all" {
			list, err := a.decisions.ListDecisions(ctx, c.Owner, p.Status != "all", limit)
			if err != nil {
				return nil, errors.New("request_unavailable")
			}
			for _, d := range list {
				if !a.decisionMachineAllowed(c, d) {
					continue
				}
				v := a.decisionToolView(d)
				if p.Kind != "" && p.Kind != "all" && v["kind"] != p.Kind {
					continue
				}
				out = append(out, v)
			}
		}
		// 发布 / 退回不属于任何一台电脑：带机器范围的凭据看不到。
		// 只读——确认只能由用户本人在网页上做。发布请求只有还在等的才算（处理过的在发布页的记录里）。
		if (p.Kind == decisionKindRelease || p.Kind == "all") && externalToolAllowed(c) && p.Status != "all" {
			list, err := a.decisionHooks().ListReleaseDecisions(ctx, c.Owner, limit)
			if err != nil {
				return nil, errors.New("request_unavailable")
			}
			for _, dv := range list {
				out = append(out, decisionViewToolMap(dv))
			}
		}
		if p.Kind == decisionKindView || p.Kind == "all" {
			views, err := a.viewToolList(ctx, c, p.Status != "all", limit)
			if err != nil {
				return nil, err
			}
			out = append(out, views...)
		}
		if p.Kind == decisionKindStorage || p.Kind == "all" {
			list, err := a.listStorageDecisions(ctx, c.Owner, p.Status != "all", limit)
			if err != nil {
				return nil, err
			}
			for _, dv := range list {
				b, _ := json.Marshal(dv)
				var v map[string]any
				_ = json.Unmarshal(b, &v)
				out = append(out, v)
			}
		}
		if p.Kind == decisionKindCriteria || p.Kind == "all" {
			props, err := a.proposalToolList(ctx, c, p.Status != "all", limit)
			if err != nil {
				return nil, err
			}
			out = append(out, props...)
		}
		if p.Kind == "all" {
			secs, err := a.secretDecisionTools().SecretToolList(ctx, ext.AgentCaller(c), p.Status != "all", limit, false, "")
			if err != nil {
				return nil, err
			}
			out = append(out, secs...)
		}
		if p.Kind == decisionKindActionAsk || p.Kind == "all" {
			asks, err := a.actionAskToolList(ctx, c, limit)
			if err != nil {
				return nil, err
			}
			out = append(out, asks...)
		}
		if p.Kind == decisionKindWorkflow || p.Kind == "all" {
			runs, err := a.workflowToolList(ctx, c, limit)
			if err != nil {
				return nil, err
			}
			out = append(out, runs...)
		}
		resp := map[string]any{}
		if len(unavailableSources) > 0 {
			resp["unavailableSources"] = unavailableSources
		}
		if p.Kind == decisionKindAccess || p.Kind == "all" {
			list, hidden := a.accessToolList(c, p.Status != "all", limit)
			out = append(out, list...)
			if hidden {
				// 只由凭据权限决定，与账户里有没有、有几张授权类请求无关。
				resp["accessHidden"], resp["accessHiddenMeaning"] = true, accessHiddenMeaning
			}
		}
		if a.agentKeys != nil && (p.Kind == "agent_key.fill" || p.Kind == "agent_key.stop" || p.Kind == "all") && agentToolAllowed(c, sessiontools.GetAgentKeyStatus) {
			kind := p.Kind
			ops, err := a.agentKeys.Decisions(ctx, c.Owner, p.Status != "all")
			if err != nil {
				return nil, err
			}
			for _, op := range ops {
				if kind != "all" && op.Card.Kind != kind {
					continue
				}
				v, err := a.agentKeyToolGet(ctx, c, op.ID)
				if err != nil {
					return nil, err
				}
				out = append(out, v.(map[string]any))
			}
		}
		resp["decisions"] = out
		return resp, nil
	case sessiontools.WithdrawDecision:
		var p struct {
			DecisionID string `json:"decisionId"`
		}
		if jsonx.DecodeStrict(raw, &p) != nil || p.DecisionID == "" || len(p.DecisionID) > 160 {
			return nil, errors.New("invalid_arguments")
		}
		if isFlowRunRef(p.DecisionID) {
			// 要撤掉确认卡就停止那次运行。
			return nil, errors.New(wire.FlowErrUserOnly)
		}
		if isViewRef(p.DecisionID) {
			return a.viewToolWithdraw(ctx, c, p.DecisionID)
		}
		if isStorageDecision(p.DecisionID) {
			return nil, storageErr("storage_confirm_requires_user")
		}
		if isProposalRef(p.DecisionID) {
			return a.proposalToolWithdraw(ctx, c, p.DecisionID)
		}
		if a.decisionHooks().DecisionRoute(p.DecisionID) == decisionRouteAgentKey {
			return nil, errors.New("user_only")
		}
		if a.decisionHooks().DecisionRoute(p.DecisionID) == decisionKindSecret {
			// 密钥请求只能用 cancel_secret_request 取消（那条路径管「只取消自己发起的」与审计）。
			return a.decisionHooks().WithdrawSecretTool()
		}
		// 老行动的提问没有「撤回」：提问的是领队 / 执行体，不需要了由云鸢在前提消失时作废。
		if isActionAskRef(p.DecisionID) {
			return nil, errors.New("not_asker")
		}
		// 工作流行动停下来等的那一步也没有「撤回」：不需要了就由用户本人终止这场行动。
		if isWorkflowDecisionRef(p.DecisionID) {
			return nil, errors.New("not_asker")
		}
		// 授权类请求（at_ / az_）不能由智能体撤回：只能由用户本人在「等你决定」里处理。
		if isAccessRef(p.DecisionID) {
			return nil, errors.New("not_asker")
		}
		if isOpsDecision(p.DecisionID) {
			d, linked, err := a.withdrawOpsDecisionTx(ctx, p.DecisionID, "", c.Owner, "mcp", &c)
			if err != nil {
				var problem mcpError
				if errors.As(err, &problem) {
					return nil, actionError(problem.code, problem.code)
				}
				return nil, err
			}
			if linked {
				view := a.decisionToolView(d)
				if d.Owner != c.Owner {
					delete(view, "answer")
					delete(view, "answeredAt")
					delete(view, "answeredBy")
				}
				return view, nil
			}
		}
		d, err := a.decisionVisibleTo(ctx, c, p.DecisionID)
		if err != nil {
			return nil, err
		}
		if !decisionAskedBy(c, d) {
			return nil, actionError("not_asker", agenttext.T(agenttext.ZH, "runtime.decision.not_asker", nil))
		}
		if !d.pending() {
			return a.decisionToolView(d), nil
		}
		d, _, err = a.finishDecision(ctx, c.Owner, d.ID, decisionWithdrawn, "", decisionByAsker, "mcp")
		if err != nil {
			return nil, errors.New("request_unavailable")
		}
		return a.decisionToolView(d), nil
	case sessiontools.NotifyUser:
		return a.agentNotifyUser(ctx, c, raw)
	case sessiontools.WaitEvents:
		return nil, sessiontools.WaitEventsRetired()
	}
	return nil, errors.New("unknown_tool")
}

func decisionAskerOf(c agentCredential) string {
	if callerSessionOf(c) != "" {
		return ""
	}
	return c.ID
}

func decisionAskedBy(c agentCredential, d AgentDecision) bool {
	if sid := callerSessionOf(c); sid != "" {
		return d.AskerCredential == "" && d.SessionID == sid
	}
	return d.AskerCredential == c.ID
}

func (a *App) decisionMachineAllowed(c agentCredential, d AgentDecision) bool {
	if decisionAskedBy(c, d) {
		return true
	}
	if d.MachineID == "" {
		return len(c.Machines) == 0
	}
	return a.agentMachineAllowed(c, d.MachineID)
}

func (a *App) decisionVisibleTo(ctx context.Context, c agentCredential, id string) (AgentDecision, error) {
	if isStorageDecision(id) {
		if err := a.storageReady(); err != nil {
			return AgentDecision{}, err
		}
		t, err := a.storage.getStorageCleanup(ctx, c.Owner, id)
		if err != nil {
			return AgentDecision{}, err
		}
		return storageDecisionRecord(t), nil
	}
	d, found, err := a.decisions.GetDecision(ctx, c.Owner, id)
	if err != nil {
		return AgentDecision{}, errors.New("request_unavailable")
	}
	if !found || !a.decisionMachineAllowed(c, d) {
		return AgentDecision{}, errors.New("not_found")
	}
	return d, nil
}

// decisionToolView 是 MCP 侧的待决项形状：与网页同源，另给一句「这意味着什么」。
// decisionViewToolMap 把网页那份待决形状原样转成工具输出（字段名一致，含 kind）。
func decisionViewToolMap(v any) map[string]any {
	b, _ := json.Marshal(v)
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	if _, ok := m["decisionId"]; !ok && m["id"] != nil {
		m["decisionId"] = m["id"]
	}
	return m
}

func (a *App) decisionToolView(d AgentDecision) map[string]any {
	if isStorageDecision(d.ID) && a.storage != nil {
		if t, err := a.storage.getStorageCleanup(context.Background(), d.Owner, d.ID); err == nil {
			return storageDecisionToolValue(t)
		}
	}
	v := a.decisionViewOf(d)
	out := map[string]any{
		"decisionId": v.ID, "kind": v.Kind, "status": v.Status, "question": v.Question, "createdAt": v.CreatedAt,
	}
	if len(v.Options) > 0 {
		out["options"] = v.Options
	}
	if v.SessionID != "" {
		out["sessionId"] = v.SessionID
	}
	if v.ExpiresAt != nil {
		out["expiresAt"] = v.ExpiresAt
	}
	if v.Approval != nil {
		approval := *v.Approval
		if ap, ok := a.approvalOf(d.ID); ok {
			approval.Outcome = ap.Outcome
		}
		out["approval"] = approval
	}
	if v.Brief != nil {
		out["brief"], out["context"] = v.Brief, v.Context
	}
	if v.AnswerCode == "brief.accept" {
		out["answerCode"] = v.AnswerCode
	}
	if v.CustomAgent != nil {
		out["customAgent"] = v.CustomAgent
	}
	// 答复送回发问会话的账：undeliverable=update_required（对方电脑需更新，更新后自动补送）/ gave_up（多次没送到，已停止重试）。
	// 答复本身已经记下，answer 照常可读；不用据此重复发问。
	if v.Undeliverable != "" {
		out["undeliverable"] = v.Undeliverable
	}
	if v.DeliveryAttempts > 0 {
		out["deliveryAttempts"] = v.DeliveryAttempts
	}
	switch d.Status {
	case decisionPending:
		out["meaning"] = "仍在等用户答复；这不是拒绝。"
	case decisionAnswered:
		out["answer"], out["answeredAt"], out["answeredBy"] = v.Answer, v.AnsweredAt, v.AnsweredBy
		out["meaning"] = "用户本人已答复，answer 是答复原文。"
	case decisionExpired:
		out["meaning"] = "到期仍没有答复；这不是拒绝。"
	case decisionWithdrawn:
		out["withdrawnBy"] = v.WithdrawnBy
		out["meaning"] = "已被撤下，没有答复；这不是拒绝。"
	}
	return out
}

// agentNotifyUser 是 notify_user：进通知中心并推锁屏。
func (a *App) agentNotifyUser(ctx context.Context, c agentCredential, raw json.RawMessage) (any, error) {
	var p struct {
		Kind    string `json:"kind"`
		Message string `json:"message"`
		Title   string `json:"title"`
	}
	if jsonx.DecodeStrict(raw, &p) != nil {
		return nil, errors.New("invalid_arguments")
	}
	switch p.Kind {
	case sessiontools.NotifyKindProgress, sessiontools.NotifyKindDone, sessiontools.NotifyKindBlocked:
	default:
		return nil, errors.New("invalid_kind")
	}
	text := textx.SanitizeForNotify(p.Message, sessiontools.NotifyMessageMaxRune)
	if text == "" {
		return nil, errors.New("message_required")
	}
	subject := textx.SanitizeForNotify(p.Title, sessiontools.NotifyTitleMaxRune)
	var sess *Session
	scope := "credential:" + c.ID
	if sid := callerSessionOf(c); sid != "" {
		s, ok := a.sessions.Get(sid)
		if !ok {
			return nil, errors.New("not_found")
		}
		sess, scope = &s, "session:"+sid
	}
	ok, retry, why := a.agentNotices.allow(c.Owner, scope, p.Kind, text)
	if !ok {
		secs := int(retry.Round(time.Second) / time.Second)
		if secs < 1 {
			secs = 1
		}
		return map[string]any{"status": "throttled", "reason": why, "retryAfterSeconds": secs}, nil
	}
	// 标题按种类 + 是谁定稿（服务端文案，与其它会话通知同一口径）；正文是智能体的那一两句话。
	who := ""
	if sess != nil {
		who = attentionSessionLabel(*sess)
		label := a.sessionWorkLabel(*sess)
		if sess.Goal != "" || label != sess.Title {
			who = textx.TruncRunes(label, 24)
		}
	} else {
		who = strings.TrimSpace(c.Name)
	}
	title := noticeTitle(p.Kind, who)
	body := text
	if subject != "" {
		body = subject + "：" + text
	}
	payload := map[string]string{"noticeKind": p.Kind}
	if sess != nil {
		payload["sessionId"], payload["machineId"] = sess.ID, sess.MachineID
	}
	now := time.Now().UTC()
	dedupeKey := "kite:agent.notice:" + scope + ":" + strconv.FormatInt(now.UnixNano(), 10)
	// 行动有主持时，成员的进展 / 完成 / 卡住只留给主持（session.notice 事件照常记、会话上也留着最近一条），
	// 不进用户的通知中心、不推手机。要经用户确认的事走决策卡，那条路不受影响。
	quiet := sess != nil && a.memberQuietUnderHost(*sess)
	if !quiet && a.notifyEnabled() && !isDevEscapeActor(c.Owner) {
		emitCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		_, _, err := a.notify.Emit(emitCtx, notify.EmitInput{
			AccountID: c.Owner, Type: notify.TypeAgentNotice, Category: notify.CategorySession,
			Title: title, Body: textx.SanitizeForNotify(body, notifySummaryRunes), Payload: jsonx.Must(payload),
			DedupeKey: dedupeKey, Urgent: p.Kind == sessiontools.NotifyKindBlocked,
		})
		cancel()
		if err != nil {
			a.log.Warn("relay: 智能体通知写入通知中心失败", zap.Error(err))
		}
	}
	if !quiet && a.pushNotifier != nil && !isDevEscapeActor(c.Owner) {
		deeplink, thread := "", "agent-notice"
		if sess != nil {
			deeplink, thread = kiteSessionDeeplink(sess.ID), sess.ID
		}
		badge := 0
		if p.Kind == sessiontools.NotifyKindBlocked {
			badge = 1
		}
		a.pushNotifier.Dispatch(pushEvent{
			UserID: c.Owner, Product: "kite", NotifType: notify.TypeAgentNotice,
			Title: title, Body: textx.SanitizeForNotify(body, pushBodyRunes),
			Deeplink: deeplink, DedupeKey: dedupeKey, ThreadID: thread, BadgeDelta: badge, TS: now.Unix(),
		})
	}
	if sess != nil {
		notice := sessionNotice{Kind: p.Kind, Text: textx.TruncRunes(text, 200), At: now}
		if changed, err := a.sessions.SetLastNotice(sess.ID, notice); err != nil {
			return nil, errors.New("persistence_unavailable")
		} else if changed {
			a.broadcastFleet()
		}
		a.emitLoopEvent(c.Owner, sessiontools.EventSessionNotice, sess, "", "",
			map[string]any{"noticeKind": p.Kind, "text": textx.TruncRunes(text, 200)}, "")
	}
	a.audit.Log(AuditEntry{
		Kind: AuditSessionPrompt, Actor: c.Owner, SessionID: func() string {
			if sess != nil {
				return sess.ID
			}
			return ""
		}(), Result: func() string {
			if quiet {
				return "held_for_host"
			}
			return "notified"
		}(), Detail: "tool=notify_user kind=" + p.Kind + sessionToolCredentialSuffix(ctx),
	})
	if quiet {
		// 如实说：这条没有发给用户，只有主持看得到。要用户做决定，让主持发决策卡。
		return map[string]any{"status": "held_for_host", "kind": p.Kind,
			"meaning": "这条没有发给用户：会话有主持，成员的进展只给主持看；主持会决定要不要告诉用户。需要用户决定的事请主持发决策卡。"}, nil
	}
	return map[string]any{"status": "sent", "kind": p.Kind}, nil
}

func noticeTitle(kind, who string) string {
	who = textx.SanitizeForNotify(who, 24)
	var title string
	switch kind {
	case sessiontools.NotifyKindDone:
		title = "已完成"
	case sessiontools.NotifyKindBlocked:
		title = "卡住了，想请你看一眼"
	default:
		title = "有新进展"
	}
	if who != "" {
		title = who + " · " + title
	}
	return textx.SanitizeForNotify(title, 48)
}

func (a *App) waitEventsResult(c agentCredential, events []AgentEvent, cursor uint64, timedOut, cursorReset bool,
	sessions, decisions map[string]bool, byDefault bool, callerSession string, continuation ...bool) (map[string]any, error) {
	// 查询不改推送状态：读到的事件不算「已送达」，提醒照常按等级送。
	resumed := len(continuation) > 0 && continuation[0]
	changedSessions, changedDecisions := map[string]bool{}, map[string]bool{}
	for _, ev := range events {
		changedSessions[ev.SessionID] = true
		changedDecisions[ev.DecisionID] = true
	}
	evs := make([]map[string]any, 0, len(events))
	for _, ev := range events {
		id := strconv.FormatUint(ev.Cursor, 10)
		class, severity := sessiontools.ClassifyEvent(ev.Kind, eventDetail(ev))
		item := map[string]any{"id": id, "cursor": id, "v": sessiontools.EventVersion, "kind": ev.Kind, "class": class, "severity": severity, "at": ev.CreatedAt}
		if ev.SessionID != "" {
			item["sessionId"] = ev.SessionID
		}
		if ev.DecisionID != "" {
			item["decisionId"] = ev.DecisionID
		}
		var detail map[string]any
		if json.Unmarshal(ev.Payload, &detail) == nil && len(detail) > 0 {
			item["detail"] = detail
		}
		evs = append(evs, item)
	}
	out := map[string]any{"schema": sessiontools.EventSchema, "events": evs, "cursor": strconv.FormatUint(cursor, 10), "timedOut": timedOut}
	if cursorReset {
		out["cursorReset"] = true
	}
	// 首次给全量状态；续等只给仍在跑或本批有事件的对象。
	watchSessions := []map[string]any{}
	idx := a.sessionPendingIndexFor(c.Owner)
	for _, s := range a.sessions.List() {
		include := sessions[s.ID]
		if byDefault {
			include = (callerSession != "" && a.memberRecipient(nil, s) == callerSession) ||
				(callerSession == "" && s.DispatchedByCredential == c.ID)
		}
		if resumed && !s.Running && !changedSessions[s.ID] {
			continue
		}
		if !include || len(watchSessions) >= 50 || !a.sessionAccessibleTo(c.Owner, s.ID) || !a.agentMachineAllowed(c, s.MachineID) {
			continue
		}
		view := a.sessionToolViewOf(s, idx)
		item := map[string]any{"sessionId": s.ID, "running": s.Running, "title": a.sessionDisplayTitle(s)}
		if s.Goal != "" {
			item["goal"] = s.Goal
		}
		if view.Waiting != nil {
			item["waiting"] = view.Waiting.Reason
		}
		if s.LastNotice != nil {
			item["lastNotice"] = s.LastNotice
		}
		watchSessions = append(watchSessions, item)
	}
	watchDecisions := []map[string]any{}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if byDefault {
		if list, err := a.decisions.ListDecisions(ctx, c.Owner, false, 50); err == nil {
			for _, d := range list {
				if resumed && !d.pending() && !changedDecisions[d.ID] {
					continue
				}
				if decisionAskedBy(c, d) && (resumed || d.pending() || len(watchDecisions) < 10) {
					watchDecisions = append(watchDecisions, a.decisionToolView(d))
				}
			}
		}
	} else {
		for id := range decisions {
			if isStorageDecision(id) {
				if t, err := a.storage.getStorageCleanup(ctx, c.Owner, id); err == nil && (!resumed || storageDecisionRecord(t).pending() || changedDecisions[id]) {
					watchDecisions = append(watchDecisions, storageDecisionToolValue(t))
				}
				continue
			}
			if d, found, err := a.decisions.GetDecision(ctx, c.Owner, id); err == nil && found && (!resumed || d.pending() || changedDecisions[id]) {
				watchDecisions = append(watchDecisions, a.decisionToolView(d))
			}
		}
	}
	if !resumed || len(watchSessions) > 0 || len(watchDecisions) > 0 {
		out["watching"] = map[string]any{"sessions": watchSessions, "decisions": watchDecisions}
	}
	if digest, belongs, err := a.wakeActionDigest(ctx, c); belongs {
		if err != nil {
			out["digestError"] = a.dossierErrorCode(err)
		} else if len(continuation) == 0 || callerSession == "" || a.waitEventDigests.include(c.Owner, callerSession, digest.Cursor, !resumed) {
			out["digest"] = digest
		}
	}
	return out, nil
}

// Delivery metadata only: no database facts are cached here. A restart or LRU
// eviction merely sends one additional digest. Scope by owner and caller session.
const waitEventDigestLimit = 1024

type waitEventDigestKey struct{ owner, session string }
type waitEventDigestEntry struct {
	key    waitEventDigestKey
	cursor string
}
type waitEventDigestCache struct {
	mu      sync.Mutex
	entries map[waitEventDigestKey]*list.Element
	recent  list.List
}

func (c *waitEventDigestCache) include(owner, session, cursor string, first bool) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	key := waitEventDigestKey{owner, session}
	if e := c.entries[key]; e != nil {
		entry := e.Value.(waitEventDigestEntry)
		send := first || entry.cursor != cursor
		e.Value = waitEventDigestEntry{key, cursor}
		c.recent.MoveToFront(e)
		return send
	}
	if c.entries == nil {
		c.entries = make(map[waitEventDigestKey]*list.Element)
	}
	if len(c.entries) >= waitEventDigestLimit {
		oldest := c.recent.Back()
		delete(c.entries, oldest.Value.(waitEventDigestEntry).key)
		c.recent.Remove(oldest)
	}
	c.entries[key] = c.recent.PushFront(waitEventDigestEntry{key, cursor})
	return true
}

// loopWaitingReason 把阻塞信号的工具名收成对外的等待原因（与会话工具 waiting.reason 同一套词）。
func loopWaitingReason(tool string) string {
	switch attentionKindForBlockedTool(tool) {
	case AttentionInput:
		return "input"
	case AttentionApproval:
		return "approval"
	}
	return "native_prompt"
}

// relayInputLabel 给转达类输入定来源标注（F19）。标注是给接收方智能体看的，不是界面文案；标注里不写待决项编号，
// 验证通过的那一条另外记进 session_notice_refs（来源 relay_answer），接收方在 get_notice_refs 的清单里核实。
//
// 只有 decisionId 指向本账号、由用户本人答复的待决项，且转达正文确实含着那条答复时，才标「用户本人答复」；
// 其余一律「未经用户确认」——转达方说什么都不能把自己的话升格成用户的话。
func (a *App) relayInputLabel(ctx context.Context, owner string, relay *sessionInputRelay, text string) (string, bool) {
	unverified := "【云鸢 · 由另一个对话里的智能体转达，未经用户确认】"
	if relay == nil || relay.DecisionID == "" {
		return unverified, false
	}
	d, found, err := a.decisions.GetDecision(ctx, owner, relay.DecisionID)
	if err != nil || !found || d.Status != decisionAnswered || d.ResolvedBy != decisionByUser {
		return unverified, false
	}
	norm := func(s string) string { return strings.Join(strings.Fields(s), " ") }
	if answer := norm(d.Answer); answer == "" || !strings.Contains(norm(text), answer) {
		return unverified, false
	}
	return "【云鸢 · 转达用户本人的答复】", true
}

// externalToolAllowed limits account-wide decisions to unscoped credentials.
func externalToolAllowed(c agentCredential) bool { return len(c.Machines) == 0 }
