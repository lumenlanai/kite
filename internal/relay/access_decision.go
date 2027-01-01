package relay

import (
	"context"
	"errors"
	"hash/fnv"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/kit/jsonx"
	"github.com/lumenlanai/kite/kit/textx"
	"github.com/lumenlanai/kite/notify"
	"github.com/lumenlanai/kite/wire"
)

// access_decision.go —— 安全类待决（接入请求、跨机单条待授权）作为「等你决定」里的 access 卡（[汇流 DC-5b]，
// 设计 第 6 节与 6.12）。
//
// 卡只是入口：答复不经过 /v1/decisions，卡上按钮直接调原端点（/v1/attach/requests/:id/approve|reject、
// /v1/authz/pending/:id/allow|reject|always），门、归属、操作密码、审计全部原样；/v1/decisions/at_…|az_…/answer|dismiss
// 回 409 decision_kind_mismatch。
//
// 数据不另存：A 类读 attachRegistry（待审批请求 + 有界 lifecycle），B 类读 crossAuthz（pending + 有界终态记录）。
// REST 列表、GET /v1/decisions/:id、WS decision.updated、MCP 都从 accessDecisionView 这一个投影取数，各自再裁剪。
//
// 顺序（V2-3 第 4 条）：同一张卡的「建通知、推 pending 帧」与「推终态、结清通知」放在同一把分段锁里。
// 建通知先读投影现态，已是终态或不存在就跳过；终态从 outbox 的安全元数据投影，不依赖可淘汰记录仍能查到。
// 推终态时通知还没建，后来的建通知会看到终态或不存在而跳过。
// 投影读取是纯读（不就地结清过期），所以分段锁里不会回调到终态投递、不会自锁。

const (
	decisionKindAccess = "access"
	// accessAttachPrefix / accessCommandPrefix 是卡号前缀：at_<接入请求号>、az_<待授权号>。
	accessAttachPrefix  = ext.AttachDecisionPrefix
	accessCommandPrefix = "az_"

	accessSubAttach  = "attach"  // A 类：智能体请求接入另一台电脑
	accessSubCommand = "command" // B 类：跨机单条待授权
	// accessSubEnroll 是 C 类：一台电脑请求接入你的账号（C13，设计）。
	accessSubEnroll = "enroll"
	// accessEnrollPrefix 是 C 类卡号前缀：en_<接入申请号>。
	accessEnrollPrefix = "en_"

	// 范围码（V2-1 第 1 条）：由 relay 给出，网页按码查文案，不自己推断范围。
	accessScopeDaemonText  = "command.daemon_text" // 同一路由、同一动作、一模一样的这段文字
	accessScopeMCPParams   = "command.mcp_params"  // 整份请求参数一致
	accessScopeAttachRoute = "attach.route"        // 来源电脑到目标电脑这条路由的临时授权

	// accessCardPending 等是 access.cardStatus：比 decisionView.Status 更细。
	accessCardPending   = "pending"
	accessCardAllowOnce = "allow_once"
	accessCardAlways    = "always"
	accessCardRejected  = "rejected"
	accessCardCovered   = "covered"
	accessCardExpired   = "expired"
	// 接入新电脑专用的四种：用户已点同意但结果还没回来 / 账号服务已批准、等电脑入册 / 已接入 / 没接成。
	accessCardApproving = "approving"
	accessCardApproved  = "approved"
	accessCardEnrolled  = "enrolled"
	accessCardFailed    = "failed"
)

func isAccessRef(id string) bool {
	return strings.HasPrefix(id, accessAttachPrefix) || strings.HasPrefix(id, accessCommandPrefix) ||
		strings.HasPrefix(id, accessEnrollPrefix) || strings.HasPrefix(id, accessAdminPrefix)
}

func accessAttachRef(requestID string) string  { return ext.AccessAttachRef(requestID) }
func accessCommandRef(pendingID string) string { return accessCommandPrefix + pendingID }
func accessEnrollRef(requestID string) string  { return accessEnrollPrefix + requestID }

// decisionAccess 是 decisionView 里 kind=access 的那一块（只给本人网页）。终态卡只带最小元数据。
type decisionAccess = ext.DecisionAccess

// accessEnroll 是 en_ 卡上的接入信息：仍在等或正在接入的卡带全量；终态卡只带 hostname / os / code。
type accessEnroll = ext.AccessEnroll

// accessParty 是来源 / 目标：kind=machine 是一台电脑，kind=agent 是一把远程凭据（MCP 来源）。
type accessParty = ext.AccessParty

// accessField 是请求里的一项：recorded=false 表示这条路径没有记下它（卡上写「未记录」）。
type accessField = ext.AccessField

// accessAsker 是发起方：selfClaimed=true 表示这是电脑上的智能体自报的名字（卡上标「它自称」）。
type accessAsker = ext.AccessAsker

type accessDefaultAgent = ext.AccessDefaultAgent

func accessFieldOf(v *SnapValue) *accessField {
	if v == nil {
		return nil
	}
	return &accessField{Value: v.Value, Recorded: v.Recorded}
}

// accessDecisionStatus 把细分状态投到牌堆共用的四种：放行、拒绝、被覆盖都是「授权已处理」= answered
// （不表示执行成功），过期是 expired。
func accessDecisionStatus(card string) string {
	switch card {
	case accessCardPending, accessCardApproving:
		return decisionPending
	case accessCardExpired:
		return decisionExpired
	}
	return decisionAnswered
}

// accessPartyOf 给来源 / 目标起人能看懂的名字：远程凭据用凭据名，电脑用显示名。
func (a *App) accessPartyOf(ctx context.Context, owner, id string) accessParty {
	if strings.HasPrefix(id, "ac_") {
		name := a.agentRequesterName(ctx, owner, id)
		return accessParty{ID: id, Name: name, Kind: "agent"}
	}
	return accessParty{ID: id, Name: a.machineLabelFor(id), Kind: "machine"}
}

// accessQuestion 是卡的一句话说明（给只读 question 的消费者，也是站内通知的正文）：不带原文与理由。
func accessQuestion(sub string, origin, target accessParty) string {
	o, t := origin.Name, target.Name
	if strings.TrimSpace(o) == "" {
		o = "一个智能体"
	}
	if strings.TrimSpace(t) == "" {
		t = "一台电脑"
	}
	if sub == accessSubEnroll {
		// 发起方在卡上单列，这句话不带主机名以外的任何字段，也是站内通知正文。
		return t + agenttext.T(agenttext.ZH, "access.question.enroll", nil)
	}
	if sub == accessSubAttach {
		return o + "请求控制" + t
	}
	return o + "请求在" + t + "上执行一项操作"
}

// accessDecisionView 按卡号取投影（纯读，不就地结清过期——过期的按 expired 呈现，由清扫产出正式终态）：
// 先查仍在等的，再查终态记录，都没有回 false。非本人的卡视作不存在。
func (a *App) accessDecisionView(owner, id string) (decisionView, bool) {
	if runID, admin := strings.CutPrefix(id, accessAdminPrefix); admin {
		r, ok := a.adminRuns.lookup(owner, runID)
		if !ok || !r.card || !a.adminOwns(owner, r.machineID) {
			return decisionView{}, false
		}
		return a.adminDecisionView(r, false), true
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	now := time.Now()
	switch {
	case strings.HasPrefix(id, accessCommandPrefix):
		rec, ok := a.crossAuthz.LookupPending(owner, strings.TrimPrefix(id, accessCommandPrefix))
		if !ok {
			return decisionView{}, false
		}
		if rec.Pending {
			return a.accessCommandPendingView(ctx, owner, rec.Event, now), true
		}
		return a.accessCommandTerminalView(ctx, owner, rec.Terminal), true
	case strings.HasPrefix(id, accessAttachPrefix):
		req, lc, pending, ok := a.attaches.requestRecord(owner, strings.TrimPrefix(id, accessAttachPrefix))
		if !ok {
			return decisionView{}, false
		}
		if pending {
			return a.accessAttachPendingView(ctx, owner, req, now), true
		}
		return a.accessAttachTerminalView(ctx, owner, lc), true
	case strings.HasPrefix(id, accessEnrollPrefix):
		if a.enrolls == nil {
			return decisionView{}, false
		}
		rec, ok := a.enrolls.view(owner, strings.TrimPrefix(id, accessEnrollPrefix))
		// 凭证已签发、电脑端还没提交时没有卡（I-E1 的反面）：网页与 MCP 都当它不存在。
		if !ok || !rec.hasCard() {
			return decisionView{}, false
		}
		return a.accessEnrollView(owner, rec, a.enrollNow()), true
	}
	return decisionView{}, false
}

// enrollNow 是接入申请统一用的时钟：登记处可以注入假时钟，投影必须跟它同一个（否则卡与申请两份现态）。
func (a *App) enrollNow() time.Time {
	if a.enrolls != nil && a.enrolls.now != nil {
		return a.enrolls.now()
	}
	return time.Now()
}

// accessEnrollView 是 en_ 卡的唯一投影入口：到期未清扫的按过期呈现（纯读，不就地结清）。
func (a *App) accessEnrollView(owner string, rec enrollRecord, now time.Time) decisionView {
	rec = expiredEnrollRecord(rec, now)
	if rec.terminal() {
		return a.accessEnrollTerminalView(owner, rec)
	}
	return a.accessEnrollPendingView(owner, rec, now)
}

// expiredEnrollRecord 把「已过有效窗口、但还没被清扫成终态」的记录按 expired 呈现。
func expiredEnrollRecord(rec enrollRecord, now time.Time) enrollRecord {
	if !rec.expired(now) {
		return rec
	}
	rec.State = enrollStatusExpired
	if rec.ResolvedAt.IsZero() {
		rec.ResolvedAt = now
	}
	return rec
}

// accessEnrollPendingView 是仍在等 / 正在接入 / 已同意还没入册的卡。target 的 ID 为空串：电脑尚未接入，
// machineId 要到入册时才由 relay 定；Name 一律用电脑端报的主机名（未接入的电脑查不到显示名）。
func (a *App) accessEnrollPendingView(owner string, rec enrollRecord, now time.Time) decisionView {
	card := rec.cardStatus()
	target := accessParty{Name: rec.Hostname, Kind: "machine"}
	exp := rec.ExpiresAt
	acc := &decisionAccess{
		Sub: accessSubEnroll, SourceID: rec.ID, CardStatus: card, Origin: rec.Origin, Target: target,
		Enroll: &accessEnroll{
			Hostname: rec.Hostname, OS: rec.OS, Platform: rec.Platform,
			NetworkAddr: rec.NetworkAddr, ExpiresAt: &exp, Code: rec.Code,
		},
	}
	dv := decisionView{
		ID: accessEnrollRef(rec.ID), Kind: decisionKindAccess, Status: accessDecisionStatus(card),
		Question: accessQuestion(accessSubEnroll, rec.Origin, target), CreatedAt: rec.CreatedAt,
		SessionID: rec.SessionID, Asker: decisionAsker{Kind: "agent", Name: rec.Origin.Name}, Access: acc,
	}
	dv.ExpiresAt = &exp
	a.markWebEntry(&dv)
	return dv
}

// accessEnrollTerminalView 是 en_ 卡的终态：只带 hostname / os / code（与 at_ 终态卡「只带最小元数据」一致）。
func (a *App) accessEnrollTerminalView(owner string, rec enrollRecord) decisionView {
	card := rec.cardStatus()
	resolved := rec.ResolvedAt
	target := accessParty{ID: rec.MachineID, Name: rec.Hostname, Kind: "machine"}
	acc := &decisionAccess{
		Sub: accessSubEnroll, SourceID: rec.ID, CardStatus: card, Origin: rec.Origin, Target: target,
		Enroll: &accessEnroll{Hostname: rec.Hostname, OS: rec.OS, Code: rec.Code},
	}
	dv := decisionView{
		ID: accessEnrollRef(rec.ID), Kind: decisionKindAccess, Status: accessDecisionStatus(card),
		Question: accessQuestion(accessSubEnroll, rec.Origin, target), CreatedAt: rec.CreatedAt,
		SessionID: rec.SessionID, MachineID: rec.MachineID, Asker: decisionAsker{Kind: "agent", Name: rec.Origin.Name},
		Access: acc,
	}
	if !resolved.IsZero() {
		dv.ResolvedAt = &resolved
	}
	if !rec.ExpiresAt.IsZero() {
		exp := rec.ExpiresAt
		dv.ExpiresAt = &exp
	}
	if dv.Status == decisionAnswered {
		dv.AnsweredAt, dv.AnsweredBy = &resolved, "user"
	}
	a.markWebEntry(&dv)
	return dv
}

// pushEnrollDecision 把 en_ 卡的最新现态推给本人网页（仍在等 / 正在接入的状态变化，例如用户点了同意）。
// 终态由登记处的 sink 走 onAccessTerminal（同一把分段锁、同一套「推终态 + 结清通知」顺序）。
func (a *App) pushEnrollDecision(owner, requestID string) {
	if owner == "" || a.enrolls == nil {
		return
	}
	id := accessEnrollRef(requestID)
	unlock := a.accessLock(owner, id)
	defer unlock()
	rec, ok := a.enrolls.view(owner, requestID)
	if !ok {
		return
	}
	a.broadcastAccessDecision(owner, a.accessEnrollView(owner, rec, a.enrollNow()))
}

func (a *App) accessCommandPendingView(ctx context.Context, owner string, ev PendingEvent, now time.Time) decisionView {
	if ev.Expired(now) {
		// LookupPending 是纯读，源记录可能已到期但尚未清扫。直接使用同一份最小终态投影，
		// 不带展示快照，也不清扫或回调 sink（调用方可能正持有 access 分段锁）。
		exp, _ := ev.ExpiresAt()
		return a.accessCommandTerminalView(ctx, owner, PendingTerminal{
			ID: ev.ID, Owner: owner, Sub: accessSubCommand, OriginMachine: ev.OriginMachine, TargetMachine: ev.TargetMachine,
			Action: ev.Action, CreatedAt: ev.CreatedAt, ExpiresAt: exp, Outcome: PendingOutcomeExpired, SettledAt: exp,
		})
	}
	origin, target := a.accessPartyOf(ctx, owner, ev.OriginMachine), a.accessPartyOf(ctx, owner, ev.TargetMachine)
	snap := ev.Snapshot
	text := ev.Command
	acc := &decisionAccess{
		Sub: accessSubCommand, SourceID: ev.ID, CardStatus: accessCardPending, Origin: origin, Target: target, Action: ev.Action,
		Source: snap.Source, Agent: accessFieldOf(snap.Agent), Workdir: accessFieldOf(snap.Workdir),
		ResolvedWorkdir: accessFieldOf(snap.ResolvedWorkdir), Path: accessFieldOf(snap.Path),
		OnceSeconds: int(a.accessOnceTTL() / time.Second),
	}
	switch snap.Source {
	case pendingSourceMCP:
		acc.Scope = accessScopeMCPParams
	case pendingSourceDaemon:
		acc.Scope = accessScopeDaemonText
	}
	acc.Text = &text
	if snap.Asker != "" {
		acc.Asker = &accessAsker{Name: snap.Asker, SelfClaimed: snap.AskerSelfClaimed}
	}
	if ev.Action == wire.RemoteActionAgent && (snap.Agent == nil || strings.TrimSpace(snap.Agent.Value) == "") {
		acc.DefaultAgent = &accessDefaultAgent{Value: a.accessDefaultAgentOf(owner, ev.TargetMachine)}
	}
	dv := decisionView{
		ID: accessCommandRef(ev.ID), Kind: decisionKindAccess, Status: decisionPending,
		Question: accessQuestion(accessSubCommand, origin, target), CreatedAt: ev.CreatedAt, MachineID: ev.TargetMachine,
		Asker: decisionAsker{Kind: "agent", Name: origin.Name}, Access: acc,
	}
	if exp, ok := ev.ExpiresAt(); ok {
		dv.ExpiresAt = &exp
	}
	return dv
}

func (a *App) accessCommandTerminalView(ctx context.Context, owner string, t PendingTerminal) decisionView {
	origin, target := a.accessPartyOf(ctx, owner, t.OriginMachine), a.accessPartyOf(ctx, owner, t.TargetMachine)
	card := string(t.Outcome)
	settled := t.SettledAt
	dv := decisionView{
		ID: accessCommandRef(t.ID), Kind: decisionKindAccess, Status: accessDecisionStatus(card),
		Question: accessQuestion(accessSubCommand, origin, target), CreatedAt: t.CreatedAt, MachineID: t.TargetMachine,
		Asker: decisionAsker{Kind: "agent", Name: origin.Name}, ResolvedAt: &settled,
		Access: &decisionAccess{Sub: accessSubCommand, SourceID: t.ID, CardStatus: card, Origin: origin, Target: target, Action: t.Action},
	}
	if !t.ExpiresAt.IsZero() {
		exp := t.ExpiresAt
		dv.ExpiresAt = &exp
	}
	if dv.Status == decisionAnswered {
		dv.AnsweredAt, dv.AnsweredBy = &settled, "user"
	}
	return dv
}

func (a *App) accessAttachPendingView(ctx context.Context, owner string, req AttachRequestPending, now time.Time) decisionView {
	origin, target := a.accessPartyOf(ctx, owner, req.OriginMachine), a.accessPartyOf(ctx, owner, req.TargetMachine)
	card := accessCardPending
	if req.Expired(now) {
		card = accessCardExpired
	}
	acc := &decisionAccess{
		Sub: accessSubAttach, SourceID: req.ID, CardStatus: card, Scope: accessScopeAttachRoute, Origin: origin, Target: target,
		Mode: req.Mode, Kind: req.Kind, OnceSeconds: int(onceApproveTTL / time.Second),
	}
	if card == accessCardPending {
		reason := req.Reason
		acc.Reason = &reason
		acc.Agent = &accessField{Value: req.Agent, Recorded: true}
		acc.Workdir = &accessField{Value: req.Root, Recorded: true}
	}
	dv := decisionView{
		ID: accessAttachRef(req.ID), Kind: decisionKindAccess, Status: accessDecisionStatus(card),
		Question: accessQuestion(accessSubAttach, origin, target), CreatedAt: req.CreatedAt, MachineID: req.TargetMachine,
		Asker: decisionAsker{Kind: "agent", Name: origin.Name}, Access: acc,
	}
	if exp, ok := req.ExpiresAtTime(); ok {
		dv.ExpiresAt = &exp
		if card == accessCardExpired {
			dv.ResolvedAt = &exp
		}
	}
	return dv
}

func (a *App) accessAttachTerminalView(ctx context.Context, owner string, lc attachRequestLifecycle) decisionView {
	origin, target := a.accessPartyOf(ctx, owner, lc.OriginMachine), a.accessPartyOf(ctx, owner, lc.TargetMachine)
	card := accessCardExpired
	switch lc.Status {
	case AttachReqStateApproved:
		card = accessCardAlways
		if lc.Once {
			card = accessCardAllowOnce
		}
	case AttachReqStateRejected:
		card = accessCardRejected
	}
	resolved := lc.ResolvedAt
	dv := decisionView{
		ID: accessAttachRef(lc.ID), Kind: decisionKindAccess, Status: accessDecisionStatus(card),
		Question: accessQuestion(accessSubAttach, origin, target), CreatedAt: lc.CreatedAt, MachineID: lc.TargetMachine,
		Asker: decisionAsker{Kind: "agent", Name: origin.Name}, ResolvedAt: &resolved,
		Access: &decisionAccess{
			Sub: accessSubAttach, SourceID: lc.ID, CardStatus: card, Origin: origin, Target: target, Mode: lc.Mode, Kind: lc.Kind,
		},
	}
	if !lc.ExpiresAt.IsZero() {
		exp := lc.ExpiresAt
		dv.ExpiresAt = &exp
	}
	if dv.Status == decisionAnswered {
		dv.AnsweredAt, dv.AnsweredBy = &resolved, "user"
	}
	return dv
}

func (a *App) accessOnceTTL() time.Duration {
	if a.authzOnceTTL > 0 {
		return a.authzOnceTTL
	}
	return defaultAuthzOnceTTL
}

// accessDefaultAgentOf 读目标电脑此刻的默认智能体（读不到按「没有设」处理，不猜一个名字）。
func (a *App) accessDefaultAgentOf(owner, target string) string {
	scope, active, err := a.effectiveScope(owner, target)
	if err != nil || !active {
		return ""
	}
	return strings.TrimSpace(scope.DefaultAgent)
}

// ── REST ──

// listAccessDecisions exposes owner decision metadata to web/native App presence.
// Approval still uses the original security endpoints and step-up gate. status=all includes retained outcomes.
// 还在等的卡一张不截（汇流 SR2-5）：网页拿它整页纠偏，截掉的卡会被当成「已经不在了」或干脆进不了牌堆。
// 待决本身有 30 分钟有效期，数量有自然上限；limit 只作用在已结清的卡上。
func (a *App) listAccessDecisions(c *gin.Context, owner string, pendingOnly bool, limit int) []decisionView {
	if !a.decisionUser(c, scopeApprovalsRead) || owner == "" {
		return nil
	}
	ctx := c.Request.Context()
	now := time.Now()
	out := []decisionView{}
	for _, ev := range a.crossAuthz.ListPending(owner) {
		out = append(out, a.accessCommandPendingView(ctx, owner, ev, now))
	}
	for _, req := range a.attaches.listRequests(owner) {
		out = append(out, a.accessAttachPendingView(ctx, owner, req, now))
	}
	if a.enrolls != nil {
		for _, rec := range a.enrolls.listPending(owner) {
			out = append(out, a.accessEnrollView(owner, rec, a.enrollNow()))
		}
	}
	var adminDone []decisionView
	// 管理员操作：本人网页拿完整卡；手机应用声明认得时只拿约定字段、只拿待办。
	handoff := a.wantsWebHandoff(c)
	if handoff || a.isUserWebSession(c) {
		for _, r := range a.adminRuns.ownersRuns(owner) {
			if !r.card || !a.adminOwns(owner, r.machineID) {
				continue
			}
			dv := a.adminDecisionView(r, false)
			if handoff {
				if dv.Status == decisionPending {
					dv.SessionID = r.initiator.session
					out = append(out, a.webHandoffViews(ctx, owner, []decisionView{dv})...)
				}
			} else if dv.Status == decisionPending {
				out = append(out, dv)
			} else if !pendingOnly {
				adminDone = append(adminDone, dv)
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	if !pendingOnly {
		done := adminDone
		for _, t := range a.crossAuthz.ListTerminals(owner) {
			done = append(done, a.accessCommandTerminalView(ctx, owner, t))
		}
		for _, lc := range a.attaches.listLifecycles(owner) {
			done = append(done, a.accessAttachTerminalView(ctx, owner, lc))
		}
		if a.enrolls != nil {
			for _, rec := range a.enrolls.listTerminal(owner) {
				done = append(done, a.accessEnrollTerminalView(owner, rec))
			}
		}
		sort.SliceStable(done, func(i, j int) bool { return done[i].CreatedAt.After(done[j].CreatedAt) })
		if limit > 0 && len(done) > limit {
			done = done[:limit]
		}
		out = append(out, done...)
	}
	return out
}

// getDecision 是 GET /v1/decisions/:id：按卡号取一张卡的权威现态（原端点回 404 / 409 后，网页据它收卡）。
// 本人网页接 at_ / az_ 与 ak_；应用里的本人接 ak_ 与 sm_ / sk_ / mc_。其余回 not_found。处理函数里显式核身份与
// owner——不依赖委托路由矩阵恰好没有登记它；越权一律 404，不带原文。
func (a *App) getDecision(c *gin.Context) {
	actor, err := a.resolveWebActor(c)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	id := c.Param("id")
	if a.decisionHooks().DecisionRoute(id) == decisionRouteAgentKey {
		a.getAgentKeyDecisionHTTP(c, actor, id)
		return
	}
	if isAppReadableCard(id) && actor != "" && a.appOwner(c, scopeApprovalsRead) {
		a.getAppDecision(c, actor, id)
		return
	}
	if appCardClass(id) != "" && actor != "" && a.appOwner(c, scopeApprovalsRead) {
		a.getAppCard(c, actor, id)
		return
	}
	if isStorageDecision(id) {
		a.getStorageDecision(c, actor, id)
		return
	}
	if !isAccessRef(id) || !a.isUserWebSession(c) || actor == "" {
		c.JSON(http.StatusNotFound, gin.H{"error": "not_found"})
		return
	}
	dv, ok := a.accessDecisionView(actor, id)
	if !ok {
		c.JSON(http.StatusNotFound, gin.H{"error": "not_found"})
		return
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, gin.H{"decision": dv})
}

// ── 推送与通知（V2-3 第 4 条）──

const accessLockStripes = 64

// accessLock 取 owner + 卡号的分段锁。
func (a *App) accessLock(owner, id string) func() {
	h := fnv.New32a()
	_, _ = h.Write([]byte(owner))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(id))
	mu := &a.accessLocks[h.Sum32()%accessLockStripes]
	mu.Lock()
	return mu.Unlock
}

// installAccessDecisionSinks 把两类 store 的终态投递接到 access 卡上（NewApp 里装一次）。
func (a *App) installAccessDecisionSinks() {
	if a.crossAuthz != nil {
		sink := func(parent context.Context, ts []PendingTerminal) {
			for _, t := range ts {
				ctx, cancel := context.WithTimeout(parent, 3*time.Second)
				dv := a.accessCommandTerminalView(ctx, t.Owner, t)
				cancel()
				a.onAccessTerminal(parent, t.Owner, dv)
			}
		}
		if s, ok := a.crossAuthz.(interface {
			SetTerminalSinkContext(func(context.Context, []PendingTerminal))
		}); ok {
			s.SetTerminalSinkContext(sink)
		} else {
			a.crossAuthz.SetTerminalSink(func(ts []PendingTerminal) { sink(context.Background(), ts) })
		}
	}
	if a.enrolls != nil {
		a.enrolls.setTerminalSinkContext(func(parent context.Context, recs []enrollRecord) {
			for _, rec := range recs {
				a.onAccessTerminal(parent, rec.Owner, a.accessEnrollTerminalView(rec.Owner, rec))
			}
		})
	}
	if a.attaches != nil {
		a.attaches.setRequestSinkContext(func(parent context.Context, ls []attachRequestLifecycle) {
			for _, lc := range ls {
				ctx, cancel := context.WithTimeout(parent, 3*time.Second)
				dv := a.accessAttachTerminalView(ctx, lc.Owner, lc)
				cancel()
				a.onAccessTerminal(parent, lc.Owner, dv)
			}
		})
	}
}

// onAccessPendingCreated 只在首次创建时调：先读现态，仍在等才推 pending 帧、建站内通知；已经结清就什么都不做。
func (a *App) onAccessPendingCreated(owner, id string) {
	if owner == "" {
		return
	}
	unlock := a.accessLock(owner, id)
	defer unlock()
	dv, ok := a.accessDecisionView(owner, id)
	if !ok || dv.Status != decisionPending {
		return
	}
	a.broadcastAccessDecision(owner, dv)
	a.emitAccessNotice(owner, dv)
}

// onAccessTerminal 在卡离开 pending 后调：投递由 outbox 元数据构造的终态帧，并把站内通知标已读。
// 不回查可淘汰的源记录；还没建的通知，之后建通知时会看到终态或不存在而跳过。
func (a *App) onAccessTerminal(ctx context.Context, owner string, dv decisionView) {
	if owner == "" {
		return
	}
	unlock := a.accessLock(owner, dv.ID)
	defer unlock()
	a.broadcastAccessDecision(owner, dv)
	a.retractAccessNotice(ctx, owner, dv.ID)
}

// refreshAccessDecisionsForMachine 在目标电脑的默认智能体改了之后，把目标是它、仍在等的智能体类卡逐张重推
// （V2-1 第 5 条）：卡上「目前的设置是 X」跟着变。推送内容从投影现取。
func (a *App) refreshAccessDecisionsForMachine(owner, machineID string) {
	if owner == "" || machineID == "" {
		return
	}
	for _, ev := range a.crossAuthz.ListPending(owner) {
		if ev.TargetMachine != machineID || ev.Action != wire.RemoteActionAgent {
			continue
		}
		id := accessCommandRef(ev.ID)
		func() {
			unlock := a.accessLock(owner, id)
			defer unlock()
			if dv, ok := a.accessDecisionView(owner, id); ok && dv.Status == decisionPending {
				a.broadcastAccessDecision(owner, dv)
			}
		}()
	}
}

// broadcastAccessDecision 把卡推给这个账号所有声明了 caps=decision-kinds 的本人网页连接（精确 owner；委托票、daemon 不收）。
// 帧里不带匹配原文与理由（6.6 第 5 条）：网页收到 pending 帧后按卡号 GET /v1/decisions/:id 取完整内容。
func (a *App) broadcastAccessDecision(owner string, dv decisionView) {
	if a.hub == nil || owner == "" {
		return
	}
	if dv.Access != nil {
		acc := *dv.Access
		acc.Text, acc.Reason = nil, nil
		dv.Access = &acc
	}
	f, err := wire.NewFrame(wire.TypeDecisionUpdated, dv)
	if err != nil {
		return
	}
	a.hub.BroadcastFilteredConn(f, func(c *wsConn) bool {
		if dv.Access != nil && dv.Access.Sub == accessSubAdmin {
			return c.decisionKinds && c.userWeb && !c.delegated && c.actor == owner
		}
		return c.decisionKinds && (c.userWeb || c.decisionApp) && c.actor == owner
	})
	a.announceAppEvent(owner, "decision", dv.ID)
}

func accessNoticeKey(id string) string { return "access:" + id }

// emitAccessNotice 建一条站内通知（每张卡一条，按卡号去重）。正文只写谁请求了什么类别的事，不带原文与理由。
func (a *App) emitAccessNotice(owner string, dv decisionView) {
	if !a.notifyEnabled() || isDevEscapeActor(owner) {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	nt, inserted, err := a.notify.Emit(ctx, notify.EmitInput{
		AccountID: owner, Type: notify.TypeAccessRequested, Category: notify.CategorySecurity,
		Title: "有一项授权请求在等你", Body: textx.SanitizeForNotify(dv.Question, 120), DedupeKey: accessNoticeKey(dv.ID),
		Payload: jsonx.Must(map[string]string{"decisionId": dv.ID}),
	})
	if err != nil {
		a.log.Warn("relay: 授权请求通知写入失败", zap.Error(err))
		return
	}
	if inserted && nt != nil {
		a.PushNew(owner, nt)
		a.RefreshUnread(context.Background(), owner)
	}
}

// retractAccessNotice 卡结清后把通知标已读，铃铛上不再挂着一件已经没人在等的事。
func (a *App) retractAccessNotice(parent context.Context, owner, id string) {
	if a.notifyStore == nil || !a.notifyEnabled() || isDevEscapeActor(owner) {
		return
	}
	ctx, cancel := context.WithTimeout(parent, 3*time.Second)
	defer cancel()
	changed, err := a.notifyStore.MarkReadByDedupe(ctx, owner, accessNoticeKey(id))
	if err != nil {
		a.log.Warn("relay: 结清授权请求通知失败", zap.Error(err))
		return
	}
	if changed {
		a.RefreshUnread(ctx, owner)
	}
}

// ── MCP：get_decision / list_decisions（只读骨架）──

// accessHiddenMeaning 是机器受限的凭据在 list 里看到的固定说明：不向用户断言「没有待授权」，也不透露数量。
const accessHiddenMeaning = "这把凭据看不到授权类请求，请用户在「等你决定」里查看。"

// accessToolView 是 MCP 侧的独立 DTO（V2-3 / 6.6）：只有编号、子类、状态、时间、来源与目标电脑（只给不限机器的凭据）
// 和按状态取的固定说明。不带匹配原文、理由、目录、智能体、方式和类型；meaning 不拼接内容。
func accessToolView(dv decisionView) map[string]any {
	out := map[string]any{"decisionId": dv.ID, "kind": decisionKindAccess, "status": dv.Status, "createdAt": dv.CreatedAt}
	card := accessCardPending
	if acc := dv.Access; acc != nil {
		out["sub"] = acc.Sub
		card = acc.CardStatus
		if acc.Origin.Kind == "machine" {
			out["originMachine"] = acc.Origin.ID
		}
		if acc.Target.Kind == "machine" && acc.Target.ID != "" {
			out["targetMachine"] = acc.Target.ID
		}
	}
	if dv.ExpiresAt != nil {
		out["expiresAt"] = *dv.ExpiresAt
	}
	out["meaning"] = accessToolMeaning(card)
	return out
}

func accessToolMeaning(card string) string {
	switch card {
	case accessCardPending:
		return "仍在等用户本人在云鸢「等你决定」里处理。智能体不能代批，也不要声称已经获得授权；原调用还在等待就继续等它返回，用户处理后再按结果决定下一步。"
	case accessCardAllowOnce, accessCardAlways, accessCardCovered:
		return "用户已放行。授权已处理，不表示执行成功。原调用还在等待就等它返回；已经返回执行结果就以那个结果为准，不要重复执行；只有原调用已经返回等待授权、又没有执行结果时，才用一字不差的同一调用重试一次。"
	case accessCardRejected:
		return "用户拒绝了这次请求。不要换个说法反复请求。"
	case accessCardExpired:
		return "到期仍没有处理；这不是拒绝，也不是授权。需要时重新发起，再请用户处理。"
	case accessCardApproving, accessCardApproved:
		return agenttext.T(agenttext.ZH, "access.tool.approving", nil)
	case accessCardEnrolled:
		return agenttext.T(agenttext.ZH, "access.tool.enrolled", nil)
	case accessCardFailed:
		return agenttext.T(agenttext.ZH, "access.tool.failed", nil)
	}
	return ""
}

// accessToolGet 是 get_decision 对 at_ / az_ 的实现：依次核对 owner（投影按 owner 取）与凭据不限机器
// （externalToolAllowed）。机器受限的凭据一律 not_found；猜编号同样 not_found。
func (a *App) accessToolGet(c agentCredential, id string) (any, error) {
	if !externalToolAllowed(c) || c.Owner == "" || strings.HasPrefix(id, accessAdminPrefix) {
		return nil, errors.New("not_found")
	}
	dv, ok := a.accessDecisionView(c.Owner, id)
	if !ok {
		return nil, errors.New("not_found")
	}
	return accessToolView(dv), nil
}

// accessToolList 是 list_decisions 对 kind=access / all 的实现。hidden=true 表示这把凭据看不到授权类请求
// （只由凭据权限决定，与账户里有没有卡、有几张卡无关）。
func (a *App) accessToolList(c agentCredential, pendingOnly bool, limit int) (out []map[string]any, hidden bool) {
	if !externalToolAllowed(c) {
		return nil, true
	}
	if c.Owner == "" {
		return nil, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	now := time.Now()
	views := []decisionView{}
	for _, ev := range a.crossAuthz.ListPending(c.Owner) {
		views = append(views, a.accessCommandPendingView(ctx, c.Owner, ev, now))
	}
	for _, req := range a.attaches.listRequests(c.Owner) {
		views = append(views, a.accessAttachPendingView(ctx, c.Owner, req, now))
	}
	if a.enrolls != nil {
		for _, rec := range a.enrolls.listPending(c.Owner) {
			views = append(views, a.accessEnrollView(c.Owner, rec, a.enrollNow()))
		}
	}
	if !pendingOnly {
		for _, t := range a.crossAuthz.ListTerminals(c.Owner) {
			views = append(views, a.accessCommandTerminalView(ctx, c.Owner, t))
		}
		for _, lc := range a.attaches.listLifecycles(c.Owner) {
			views = append(views, a.accessAttachTerminalView(ctx, c.Owner, lc))
		}
		if a.enrolls != nil {
			for _, rec := range a.enrolls.listTerminal(c.Owner) {
				views = append(views, a.accessEnrollTerminalView(c.Owner, rec))
			}
		}
	}
	sort.SliceStable(views, func(i, j int) bool { return views[i].CreatedAt.After(views[j].CreatedAt) })
	if limit > 0 && len(views) > limit {
		views = views[:limit]
	}
	out = make([]map[string]any, 0, len(views))
	for _, dv := range views {
		out = append(out, accessToolView(dv))
	}
	return out, false
}
