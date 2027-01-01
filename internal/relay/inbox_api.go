package relay

import (
	"context"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	sessiontools "github.com/lumenlanai/kite/mcptools"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/notify"
	"github.com/lumenlanai/kite/wire"
)

// inbox_api.go —— 「等你决定」收件箱的外部门面。
//
// 统一的是对外的一层：REST /v1/decisions、WS decision.updated、MCP get / list / withdraw。门面按 ID 前缀分派：
// dc_ / av_ 走提问表，vw_ 走待看表。原 ask 存储（AgentDecisionStore）及一切答复来源认证只读 ask，不换成门面：
// decisionInjectText、relayInputLabel、watching.decisions、远程待答列表、桌面详情、投递确认都不涉及 vw_。

// webIdentityOf 取本请求已验签的身份（webAuth 中间件放进上下文）。
func webIdentityOf(c *gin.Context) (Identity, bool) {
	return ext.WebPrincipal(c)
}

// decisionKinds 是 GET /v1/decisions 响应里的 kinds：网页据它判断对端是不是认得待看记录的新 relay
// （旧 relay 没有这个字段，网页退回只算提问与可作答的会话停顿）。
// decisionKinds 由本包常量拼出，与 sessiontools.DecisionKinds 逐项对账（decision_kinds_test.go）；校验一律用 validDecisionKind。
var decisionKinds = []string{decisionKindMachineRemoval, decisionKindMachineMerge, "agent_key.fill", "agent_key.stop", decisionKindStorage, decisionKindAsk, decisionKindView, decisionKindCriteria, decisionKindRelease, decisionKindSecret, decisionKindActionAsk, decisionKindWorkflow, decisionKindAccess, decisionKindAcceptancePlan, decisionKindCreateConfirm, decisionKindMediaQuote, decisionKindServerAccess, decisionKindCustomAgent, decisionKindMCPChange, decisionKindSkillChange, decisionKindDossierExpand, "machine_quota", "secret_mode", "server_setup", "bot_result", decisionKindPermissionSwitch, decisionKindFlowRun, decisionKindOpsSwitch}

// validDecisionKind：网页接口与 list_decisions 共用的 kind 校验（另认 all）。
func validDecisionKind(kind string) bool {
	return kind == "all" || slices.Contains(decisionKinds, kind)
}

func (a *App) contributedDecisionKind(kind string) bool {
	for _, family := range a.decisionFamilies {
		if family.Family == kind {
			return true
		}
	}
	return false
}

func (a *App) validDecisionKind(kind string) bool {
	return validDecisionKind(kind) || a.contributedDecisionKind(kind)
}

func (a *App) extraDecisionKinds() []string {
	kinds := make([]string, 0, len(a.decisionFamilies))
	for _, family := range a.decisionFamilies {
		if !validDecisionKind(family.Family) {
			kinds = append(kinds, family.Family)
		}
	}
	return kinds
}

// getDecisionsInbox 是 GET /v1/decisions 的门面实现。
//
//	kind=ask（缺省）只列提问，与此前逐字节一致；kind=view 只列待看；kind=criteria_change 只列主持申请改达成条件的待决项；
//	kind=release 只列智能体请你确认的发布 / 退回；
//	kind=secret 只列智能体请你粘贴的密钥请求（只给本人网页或手机应用用户委托身份，只有元数据）；kind=all 全都列。
//	各张表各按 limit 取再合并，待看记录与申请不会挤掉提问。
//	caps=web_handoff 且为手机应用里的账号本人时，另列出只能去网页办的验收方案、密钥填写 / 停用、管理员操作与发布 / 验收环境确认（只含约定字段，只列待办）。
//	发布 / 验收环境确认卡的完整内容只给网页本人：手机应用不带该 caps、以及其它委托票一张也不列。
//	委托短票读待看记录须另持有 fleet.read（与 /debug-asks 同档），否则 403。
func (a *App) getDecisionsInbox(c *gin.Context, actor string) {
	kind := strings.TrimSpace(c.DefaultQuery("kind", decisionKindAsk))
	if !a.validDecisionKind(kind) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_kind"})
		return
	}
	status := strings.TrimSpace(c.DefaultQuery("status", "pending"))
	if status != "pending" && status != "all" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_status"})
		return
	}
	limit, _ := strconv.Atoi(c.DefaultQuery("limit", "100"))
	if c.Query("cursor") != "" && kind != decisionKindSecret {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_arguments"})
		return
	}
	if kind == decisionKindSecret {
		a.decisionHooks().GetSecretDecisionPage(c, actor, status == "pending", limit)
		return
	}
	withViews := kind == decisionKindView || kind == "all"
	withProposals := kind == decisionKindCriteria || kind == "all"
	withReleases := kind == decisionKindRelease || kind == "all"
	if withViews || withProposals || withReleases {
		if id, ok := webIdentityOf(c); ok && !delegatedHasScope(id.IsDelegated(), id.Scopes, scopeFleetRead) {
			c.JSON(http.StatusForbidden, gin.H{"error": "forbidden", "requiredScope": scopeFleetRead})
			return
		}
	}
	ctx := c.Request.Context()
	out := []decisionView{}
	confirmApp := a.wantsDeviceConfirm(c)
	var unavailableSources []string
	handoff := a.wantsWebHandoff(c)
	if (kind == decisionKindAcceptancePlan || kind == "all") && (a.isUserWebSession(c) || handoff) {
		plans, err := a.listAcceptancePlans(ctx, actor)
		if err != nil {
			unavailableSources = append(unavailableSources, "flicker")
		} else {
			views := acceptancePlanViews(plans, a.textOverlay.Unit("eco.rt.decision.acceptance_asker", nil))
			if handoff {
				views = a.webHandoffViews(ctx, actor, views)
			}
			out = append(out, views...)
		}
	}
	if (kind == decisionKindCreateConfirm || kind == "all") && a.decisionUser(c, scopeApprovalsRead) {
		if a.projectsSource().CreationConfirmationsEnabled() {
			items, err := a.projectsSource().CreationConfirmations(ctx, actor, "create_inbox")
			if err != nil {
				unavailableSources = append(unavailableSources, "lumi")
			} else {
				out = append(out, createConfirmViews(items, a.textOverlay.Unit("eco.rt.decision.create_asker", nil))...)
			}
		}
	}
	if (kind == decisionKindMediaQuote || kind == "all") && a.isUserWebSession(c) && a.mediaQuotesConfigured {
		items, err := a.decisionHooks().ListMediaQuotes(ctx, actor, webBearerToken(c))
		if err != nil {
			unavailableSources = append(unavailableSources, "platform")
		} else {
			out = append(out, items...)
		}
	}
	if kind == decisionKindAsk || kind == decisionKindMachineRemoval || kind == decisionKindMachineMerge || kind == decisionKindServerAccess || kind == "machine_quota" || a.contributedDecisionKind(kind) || kind == decisionKindOpsSwitch || kind == decisionKindCustomAgent || kind == decisionKindMCPChange || kind == decisionKindSkillChange || kind == decisionKindDossierExpand || kind == decisionKindPermissionSwitch || kind == decisionKindFlowRun || kind == "all" {
		list, err := a.tableDecisionViews(c, actor, kind, status == "pending", limit, handoff)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "request_unavailable"})
			return
		}
		out = append(out, list...)
	}
	if withViews {
		filter := viewFilterPending
		if status == "all" {
			filter = viewFilterAll
		}
		list, err := a.views.List(ctx, actor, filter, limit)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "request_unavailable"})
			return
		}
		a.warnInboxTruncated(decisionKindView, len(list), limit)
		for _, v := range list {
			out = append(out, a.viewDecisionOf(v))
		}
	}
	if kind == decisionKindStorage || kind == "all" {
		list, err := a.listStorageDecisions(ctx, actor, status == "pending", limit)
		if err != nil {
			storageWriteError(c, err)
			return
		}
		out = append(out, list...)
	}
	if withProposals {
		list, err := a.listProposalDecisions(ctx, actor, status == "pending", limit)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "request_unavailable"})
			return
		}
		a.warnInboxTruncated(decisionKindCriteria, len(list), limit)
		out = append(out, list...)
	}
	// 发布请求只有等你处理的才算（处理过的在发布页的记录里看）。
	if withReleases && status == "pending" {
		list, err := a.decisionHooks().ListReleaseDecisions(ctx, actor, limit)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "request_unavailable"})
			return
		}
		a.warnInboxTruncated(decisionKindRelease, len(list), limit)
		out = append(out, list...)
	}
	if kind == "all" {
		list, err := a.decisionHooks().ListSecretDecisions(c, actor, status == "pending", limit, "")
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "request_unavailable"})
			return
		}
		out = append(out, list...)
	}
	out, unavailableSources, failed := a.addAgentKeyDecisions(c, actor, kind, status, handoff, out, unavailableSources)
	if failed {
		return
	}
	// 老行动里在等你答复的提问：只有本人网页或手机应用用户委托身份列得到（其它委托票、远程凭据不列；答复也只给本人）。
	withActionAsks := (kind == decisionKindActionAsk || kind == "all") && a.decisionUser(c, scopeApprovalsRead)
	if withActionAsks && status == "pending" {
		list, err := a.listActionAskDecisions(ctx, actor, limit)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "request_unavailable"})
			return
		}
		a.warnInboxTruncated(decisionKindActionAsk, len(list), limit)
		out = append(out, list...)
	}
	// 工作流行动停下来等你的那一步：同样只给本人网页或手机应用用户委托身份（答复的门见 answerWorkflowDecision）。
	withWorkflows := (kind == decisionKindWorkflow || kind == "all") && a.decisionUser(c, scopeApprovalsRead)
	if withWorkflows && status == "pending" {
		list, err := a.listWorkflowDecisions(ctx, actor, limit)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "request_unavailable"})
			return
		}
		a.warnInboxTruncated(decisionKindWorkflow, len(list), limit)
		out = append(out, list...)
	}
	// 接入请求与跨机单条待授权（[汇流 DC-5b]）：只有本人网页或手机应用用户委托身份列得到（其它委托票、远程凭据、daemon 票不列）。
	withAccess := kind == decisionKindAccess || kind == "all"
	accessPending := -1
	if withAccess {
		list := a.listAccessDecisions(c, actor, status == "pending", limit)
		if a.decisionUser(c, scopeApprovalsRead) {
			accessPending = 0
			for _, dv := range list {
				if dv.Status == decisionPending {
					accessPending++
				}
			}
		}
		a.warnInboxTruncated(decisionKindAccess, len(list), limit)
		out = append(out, list...)
	}
	if withViews || withProposals || withReleases || withActionAsks || withWorkflows || withAccess || kind == "agent_key.fill" || kind == "agent_key.stop" {
		sort.SliceStable(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	}
	for i := range out {
		a.markWebEntry(&out[i])
		if confirmApp {
			a.attachAppAnswer(ctx, actor, &out[i])
		}
	}
	c.Header("Cache-Control", "no-store")
	resp := gin.H{"decisions": out, "kinds": sessiontools.WithDecisionKinds(a.extraDecisionKinds()...), "features": a.decisionFeatures()}
	if len(unavailableSources) > 0 {
		resp["unavailableSources"] = unavailableSources
	}
	if accessPending >= 0 {
		// 授权类卡的完整快照标记（汇流 SR2-5）：还在等的授权卡全在这一页里、一张不截，网页可以放心拿它纠偏。
		resp["accessPending"] = gin.H{"total": accessPending, "complete": true}
	}
	c.JSON(http.StatusOK, resp)
}

// tableDecisionViews 读提问表那一支：按种类挑出要列的卡，运行确认卡按来人给完整卡、约定字段或不列。
func (a *App) tableDecisionViews(c *gin.Context, actor, kind string, pendingOnly bool, limit int, handoff bool) ([]decisionView, error) {
	ctx := c.Request.Context()
	var list []AgentDecision
	var err error
	if a.isUserWebSession(c) {
		list, err = a.decisions.ListDecisions(ctx, actor, pendingOnly, limit)
	} else {
		// 运行确认卡的完整内容只给网页本人：别人列不出的在取数时就排除，不占 limit 的名额。
		handoffCards := handoff && (kind == decisionKindFlowRun || kind == "all")
		list, err = a.decisions.ListDecisionsHidingRunCards(ctx, actor, pendingOnly, handoffCards, limit)
	}
	if err != nil {
		return nil, err
	}
	a.warnInboxTruncated(decisionKindAsk, len(list), limit)
	out := []decisionView{}
	for _, d := range list {
		v := a.decisionViewOf(d)
		switch {
		case kind != "all" && v.Kind != kind:
		case handoff && v.Kind == decisionKindFlowRun:
			out = append(out, a.webHandoffViews(ctx, actor, []decisionView{v})...)
		default:
			if a.wantsDeviceConfirm(c) {
				// 正文读不到时这张照列、只是不带正文；应用按卡号读时再报错。
				if err := a.enrichMCPChangeView(ctx, d, &v); err != nil && a.log != nil {
					a.log.Warn("补技能正文失败", zap.String("decision", d.ID), zap.Error(err))
				}
			}
			out = append(out, v)
		}
	}
	return out, nil
}

// addAgentKeyDecisions 把密钥卡接到收件箱后面。认得逐笔确认的应用拿完整卡（卡上能办）；只会去网页办的应用仍拿精简卡。
// failed=true 时已经写好错误响应。
func (a *App) addAgentKeyDecisions(c *gin.Context, actor, kind, status string, handoff bool, out []decisionView, unavailable []string) (_ []decisionView, _ []string, failed bool) {
	fullKeys := a.isUserWebSession(c) || a.wantsDeviceConfirm(c)
	if a.agentKeys == nil || !fullKeys && !handoff || kind != "all" && kind != "agent_key.fill" && kind != "agent_key.stop" {
		return out, unavailable, false
	}
	handoff = handoff && !fullKeys
	ctx := c.Request.Context()
	list, err := a.listAgentKeyDecisions(ctx, actor, handoff || status == "pending", kind)
	switch {
	case err != nil && handoff:
		// 附带列出的来源读不到，不连累手机应用本来就看得到的卡。
		unavailable = append(unavailable, "agent_keys")
	case err != nil:
		c.JSON(http.StatusInternalServerError, gin.H{"error": "request_unavailable"})
		return nil, nil, true
	case handoff:
		out = append(out, a.webHandoffViews(ctx, actor, list)...)
	default:
		out = append(out, list...)
	}
	return out, unavailable, false
}

// decisionFeatures 是此刻真正就绪的能力。应用据它决定卡上能不能直接办。
func (a *App) decisionFeatures() []string {
	if a.deviceConfirmReady() {
		return []string{wire.CapDeviceConfirmV1}
	}
	return []string{}
}

// warnInboxTruncated：某一类待决卡取满了单次上限——多半还有更多没列出来。网页拿这份当「全部在等你的」，
// 所以截断不能无声无息：记一条告警，查得到是哪一类。上限本身不动——每一张在等你的卡都该看得见，游标会把卡藏到滚动之后。
func (a *App) warnInboxTruncated(kind string, got, limit int) {
	if a.log == nil || limit <= 0 || got < limit {
		return
	}
	a.log.Warn("relay: 待决卡取满单次上限，可能还有更多没列出来", zap.String("kind", kind), zap.Int("limit", limit))
}

// postDecisionOpen 是 POST /v1/decisions/:id/open：用户点「打开」。只认待看记录（vw_）；提问不能「打开」。
// 委托短票须持有 machines.write（路由矩阵已要求；与 /debug-tunnels 同档）。
func (a *App) postDecisionOpen(c *gin.Context) {
	actor, err := a.resolveWebActor(c)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	id := c.Param("id")
	if !isViewRef(id) {
		c.JSON(http.StatusConflict, gin.H{"error": "decision_kind_mismatch"})
		return
	}
	var req struct {
		IdempotencyKey string `json:"idempotencyKey"`
		// Path 是评审重点里某一条的落点：只改这一次进入后落到哪一页，不改待看记录里的路径。
		Path string `json:"path"`
	}
	_ = c.ShouldBindJSON(&req)
	enterPath := ""
	if strings.TrimSpace(req.Path) != "" {
		var ok bool
		if enterPath, ok = wire.SafeDebugPath(req.Path); !ok {
			c.JSON(http.StatusBadRequest, gin.H{"error": wire.DebugAskCodePathInvalid})
			return
		}
	}
	res, oerr := a.openView(c.Request.Context(), viewOpenIn{
		Actor: actor, ViewID: id, IdemKey: strings.TrimSpace(req.IdempotencyKey), Via: webOpenVia(c),
	})
	if oerr != nil {
		body := gin.H{"error": oerr.Code}
		if oerr.Reason != "" {
			body["reason"] = oerr.Reason
		}
		c.JSON(oerr.Status, body)
		return
	}
	tv := a.tunnelViewOf(res.Rec, res.Ticket)
	landing := res.View.Path
	if enterPath != "" {
		landing = enterPath
	}
	tv.EnterURL = a.tunnelEnterURLAt(res.Rec, res.Ticket, landing)
	c.JSON(http.StatusOK, gin.H{"decision": a.viewDecisionOf(res.View), "tunnel": tv, "already": res.Already})
}

// webOpenVia：委托短票走的打开记 delegate，用户本人的网页登录记 web。
func webOpenVia(c *gin.Context) string {
	if isDelegatedRequest(c) {
		return viewViaDelegate
	}
	return viewViaWeb
}

// dismissViewDecision withdraws a view for its owner using web or native App presence.
func (a *App) dismissViewDecision(c *gin.Context, actor, id string) {
	if !a.decisionUser(c, scopeApprovalsWrite) {
		c.JSON(http.StatusForbidden, gin.H{"error": "forbidden"})
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 5*time.Second)
	defer cancel()
	res, err := a.skipView(ctx, actor, id)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "request_unavailable"})
		return
	}
	switch res.Kind {
	case viewOpNotFound:
		c.JSON(http.StatusNotFound, gin.H{"error": "not_found"})
	case viewOpSkipped:
		c.JSON(http.StatusOK, gin.H{"decision": a.viewDecisionOf(res.View)})
	case viewOpBusyOpening:
		c.JSON(http.StatusConflict, gin.H{"error": "view.busy_opening", "decision": a.viewDecisionOf(res.View)})
	default:
		c.JSON(http.StatusConflict, gin.H{"error": "decision_not_pending", "decision": a.viewDecisionOf(res.View)})
	}
}

// ── 旧入口对旧 debug ask 的统一策略─────────────────────────────────────

// legacyDebugAskRef 判定一个引用是不是第二步数据合并之前留下的旧调试页通知：不是 vw_ 前缀，
// 且按通知库（当前模式对应的表）能查到一条 type=debug.tunnel.ask 的通知——不管它是 pending 还是已处理
// （启动清理尚未覆盖到的 pending，例如 fence 刚恢复的账号，也在此列）。
// err != nil 表示通知库此刻查不了（fence / 存储不可用），调用方按「暂时不可用」处理，不放行。
func (a *App) legacyDebugAskRef(ctx context.Context, owner, ref string) (bool, error) {
	if isViewRef(ref) || a.notifyStore == nil {
		return false, nil
	}
	n, found, err := a.getDelegateDebugAsk(ctx, owner, ref)
	if err != nil {
		return false, err
	}
	return found && n != nil && n.Type == notify.TypeDebugTunnelAsk, nil
}

// postNotificationActionOnView 是 POST /v1/notifications/:id/action 对 vw_ 的分派（旧网页的垫片， 删）。
//
//	accept  → 统一的打开服务（委托短票须另持有 machines.write；通知动作的路由只要求 notifications.write）；
//	dismiss → 「不用看了」，只允许用户本人的非委托身份。
func (a *App) postNotificationActionOnView(c *gin.Context, actor string) {
	var req notifyActionRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求体无效"})
		return
	}
	id := c.Param("id")
	switch strings.TrimSpace(req.Action) {
	case "accept":
		if ident, ok := webIdentityOf(c); ok && !delegatedHasScope(ident.IsDelegated(), ident.Scopes, scopeMachinesWrite) {
			c.JSON(http.StatusForbidden, gin.H{"error": "forbidden", "requiredScope": scopeMachinesWrite})
			return
		}
		res, oerr := a.openView(c.Request.Context(), viewOpenIn{Actor: actor, ViewID: id, Via: webOpenVia(c)})
		if oerr != nil {
			c.JSON(oerr.Status, gin.H{"error": oerr.Code})
			return
		}
		tv := a.tunnelViewOf(res.Rec, res.Ticket)
		tv.EnterURL = a.tunnelEnterURLAt(res.Rec, res.Ticket, res.View.Path)
		c.JSON(http.StatusOK, gin.H{"actionState": string(notify.ActionAccepted), "tunnel": tv})
	case "dismiss":
		if isDelegatedRequest(c) {
			c.JSON(http.StatusForbidden, gin.H{"error": "forbidden"})
			return
		}
		res, err := a.skipView(c.Request.Context(), actor, id)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "处理失败"})
			return
		}
		switch res.Kind {
		case viewOpNotFound:
			c.JSON(http.StatusNotFound, gin.H{"error": "通知不存在"})
		case viewOpBusyOpening:
			c.JSON(http.StatusConflict, gin.H{"error": "view.busy_opening"})
		default:
			// 已经定了局的（含刚刚被我们了结的）：只回报当前真实状态，不翻回。
			state := notify.ActionDismissed
			if res.View.Status == decisionAnswered {
				state = notify.ActionAccepted
			}
			c.JSON(http.StatusOK, gin.H{"actionState": string(state)})
		}
	default:
		c.JSON(http.StatusBadRequest, gin.H{"error": "action 仅支持 accept / dismiss"})
	}
}

const decisionKindDossierExpand = "dossier_expand"

const decisionKindOpsSwitch = "ops_switch"

const decisionKindServerAccess = "server_access"
