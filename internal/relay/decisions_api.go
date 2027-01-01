package relay

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/wire"
)

// decisions_api.go 提供网页「等你决定」的 REST 接口。与 MCP 的 list_decisions /
// get_decision 读同一张待决项表；答复与撤下只给本人网页或精确受理的手机应用用户委托身份。
//
// 失败只回稳定码，文案在前端按码出。

// getDecisions 列待决项：status=pending（默认）只列仍在等的；all 连已结束的一起列（最近的在前）。
// kind=ask（缺省）只列提问，kind=view 只列待看记录，kind=all 两者都列（门面见 inbox_api.go）。
func (a *App) getDecisions(c *gin.Context) {
	actor, err := a.resolveWebActor(c)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	a.getDecisionsInbox(c, actor)
}

// postDecisionAnswer 用户答复一条待决项：与 WS review.response 走同一处（resolveSessionReview）。
func (a *App) postDecisionAnswer(c *gin.Context) {
	if a.webEntryRefused(c.Param("id")) && rejectWebEntry(c) {
		return
	}
	if isOpsDecision(c.Param("id")) {
		a.answerOpsDecision(c)
		return
	}
	if isPermissionAskRef(c.Param("id")) {
		a.answerPermissionAsk(c)
		return
	}
	if strings.HasPrefix(c.Param("id"), accessEnrollPrefix) && a.appCardAnswering(c) {
		a.answerAppEnrollCard(c)
		return
	}
	if cards, ok := a.releaseCards(); ok && a.decisionHooks().DecisionRoute(c.Param("id")) == decisionKindRelease && a.appCardAnswering(c) {
		a.answerAppReleaseCard(c, cards, c.Param("id"))
		return
	}
	if strings.HasPrefix(c.Param("id"), "mc_") {
		a.answerMCPChangeDecision(c)
		return
	}
	if strings.HasPrefix(c.Param("id"), "sk_") {
		a.answerSkillChangeDecision(c)
		return
	}
	if strings.HasPrefix(c.Param("id"), "mr_") || strings.HasPrefix(c.Param("id"), "mg_") {
		a.postMachineIdentityDecisionAnswer(c)
		return
	}
	if isStorageDecision(c.Param("id")) {
		a.answerStorageDecision(c)
		return
	}

	actor, err := a.resolveWebActor(c)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	if !a.requireDecisionUser(c) {
		return
	}
	id := c.Param("id")
	if isFlowRunRef(id) {
		c.JSON(http.StatusConflict, gin.H{"error": "decision_kind_mismatch"})
		return
	}
	route := a.decisionHooks().DecisionRoute(id)
	if strings.HasPrefix(id, machineQuotaPrefix) {
		c.JSON(http.StatusConflict, gin.H{"error": "decision_kind_mismatch"})
		return
	}
	if route == ext.DecisionRoutePlugin {
		a.answerPluginCard(c, actor, id)
		return
	}
	if a.decisionHooks().DecisionRoute(c.Param("id")) == decisionKindCreateConfirm {
		a.decisionHooks().AnswerCreateConfirmDecision(c, actor, c.Param("id"))
		return
	}
	if a.decisionHooks().DecisionRoute(c.Param("id")) == decisionKindMediaQuote {
		a.decisionHooks().AnswerMediaQuoteDecision(c, actor, c.Param("id"))
		return
	}
	if isAcceptancePlanRef(c.Param("id")) {
		a.answerAcceptancePlanDecision(c, actor, c.Param("id"))
		return
	}

	if a.decisionHooks().DecisionRoute(c.Param("id")) == decisionRouteAgentKey {
		c.JSON(http.StatusConflict, gin.H{"error": "decision_kind_mismatch"})
		return
	}

	if isAccessRef(c.Param("id")) {
		// 安全类卡不经过这里：按钮直接调原端点（/v1/attach/requests/…、/v1/authz/pending/…），门与审计都在那条路径上。
		c.JSON(http.StatusConflict, gin.H{"error": "decision_kind_mismatch"})
		return
	}
	if a.decisionHooks().DecisionRoute(c.Param("id")) == decisionKindSecret {
		// 密钥请求不在卡上答复：粘贴与拒绝都在密钥保管应用的嵌入框里完成。
		postSecretDecisionMismatch(c)
		return
	}
	if isActionAskRef(c.Param("id")) {
		// 老行动的提问：与行动中心的选项按钮走同一段结清（先投递再结清）。
		a.answerActionAskDecision(c, actor, c.Param("id"))
		return
	}
	if isWorkflowDecisionRef(c.Param("id")) {
		// 工作流行动的等待：与行动页的回应接口走同一段（CAS 里比对这一次等待）。
		a.answerWorkflowDecision(c, actor, c.Param("id"))
		return
	}
	var req struct {
		Answer string `json:"answer"`
	}
	if c.ShouldBindJSON(&req) != nil || strings.TrimSpace(req.Answer) == "" || len(req.Answer) > 16000 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "answer_required"})
		return
	}
	if a.decisionHooks().DecisionRoute(id) == decisionRouteContainer {
		a.decisionHooks().AnswerContainerDecision(c, actor, id, req.Answer)
		return
	}
	if isViewRef(id) {
		// 待看记录不是提问：不能被答复，打开走 /decisions/:id/open。
		c.JSON(http.StatusConflict, gin.H{"error": "decision_kind_mismatch"})
		return
	}
	if isProposalRef(id) {
		a.answerProposalDecision(c, actor, id, req.Answer)
		return
	}
	if a.decisionHooks().DecisionRoute(id) == decisionKindRelease {
		// 发布请求不在卡上答复：确认与退回只在发布页、过了近期登录验证才会进行。
		c.JSON(http.StatusConflict, gin.H{"error": "decision_kind_mismatch"})
		return
	}
	d, found, err := a.decisions.GetDecision(c.Request.Context(), actor, id)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "request_unavailable"})
		return
	}
	if !found {
		c.JSON(http.StatusNotFound, gin.H{"error": "not_found"})
		return
	}
	if !d.pending() {
		c.JSON(http.StatusConflict, gin.H{"error": "decision_not_pending", "decision": a.decisionViewOf(d)})
		return
	}
	// 封闭卡只认给出的选项（码或旧中文原文都行）：自由文字当场回 400，卡片不出队。
	// 兜底仍在 finishDecision：WS 那条路不经过这里。
	if _, closed := relayChoiceFamily(d, a.decisionFamilies...); closed {
		if _, err := normalizeRelayChoice(d, req.Answer, a.decisionFamilies...); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": errDecisionChoiceInvalid})
			return
		}
	}
	if strings.HasPrefix(id, customAgentDecisionPrefix) {
		if !a.isUserWebSession(c) {
			c.JSON(http.StatusForbidden, gin.H{"error": "answer_in_app"})
			return
		}
		current, changed, err := a.finishDecision(c.Request.Context(), actor, id, decisionAnswered, req.Answer, decisionByUser, a.decisionViaOfRequest(c))
		switch {
		case err != nil:
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "request_unavailable"})
		case !changed:
			c.JSON(http.StatusConflict, gin.H{"error": "decision_not_pending", "decision": a.decisionViewOf(current)})
		default:
			c.JSON(http.StatusOK, gin.H{"decision": a.decisionViewOf(current)})
		}
		return
	}
	f, _ := wire.NewFrame(wire.TypeReviewResponse, wire.ReviewAnswer{ReqID: id, Answer: req.Answer})
	if !a.resolveSessionReview(actor, f, a.decisionViaOfRequest(c), true) {
		// 并发里被别处先答 / 撤下了，或这一刻不允许送达（凭据失效）：如实回现状。
		if current, ok, _ := a.decisions.GetDecision(c.Request.Context(), actor, id); ok && !current.pending() {
			c.JSON(http.StatusConflict, gin.H{"error": "decision_not_pending", "decision": a.decisionViewOf(current)})
			return
		}
		c.JSON(http.StatusForbidden, gin.H{"error": "execution_denied"})
		return
	}
	current, _, _ := a.decisions.GetDecision(c.Request.Context(), actor, id)
	c.JSON(http.StatusOK, gin.H{"decision": a.decisionViewOf(current)})
}

// postDecisionDismiss 用户本人撤下一条待决项（「不需要了」）：没有答复，不是拒绝。
func (a *App) postDecisionDismiss(c *gin.Context) {
	actor, err := a.resolveWebActor(c)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	if !a.requireDecisionUser(c) {
		return
	}
	id := c.Param("id")
	if a.webEntryRefused(id) && rejectWebEntry(c) {
		return
	}
	if isFlowRunRef(id) {
		c.JSON(http.StatusConflict, gin.H{"error": "decision_kind_mismatch"})
		return
	}
	if strings.HasPrefix(id, machineQuotaPrefix) {
		if a.requireOwnerWebDecision(c) {
			a.dismissMachineQuotaCard(c, actor, id)
		}
		return
	}
	if a.decisionHooks().DecisionRoute(id) == ext.DecisionRoutePlugin {
		a.dismissPluginCard(c, actor, id)
		return
	}
	if isAcceptancePlanRef(c.Param("id")) || a.decisionHooks().DecisionRoute(c.Param("id")) == decisionKindCreateConfirm || a.decisionHooks().DecisionRoute(c.Param("id")) == decisionKindMediaQuote {
		c.JSON(http.StatusConflict, gin.H{"error": "decision_kind_mismatch"})
		return
	}

	if a.decisionHooks().DecisionRoute(c.Param("id")) == decisionRouteAgentKey {
		a.dismissAgentKeyDecisionHTTP(c, actor, c.Param("id"))
		return
	}

	if isAccessRef(c.Param("id")) {
		// 安全类卡不经过这里：按钮直接调原端点（/v1/attach/requests/…、/v1/authz/pending/…），门与审计都在那条路径上。
		c.JSON(http.StatusConflict, gin.H{"error": "decision_kind_mismatch"})
		return
	}
	if isViewRef(c.Param("id")) {
		a.dismissViewDecision(c, actor, c.Param("id"))
		return
	}
	if a.decisionHooks().DecisionRoute(c.Param("id")) == decisionKindSecret {
		// 密钥请求没有「不需要了」：拒绝在密钥保管应用的框里，智能体不要了会自己取消。
		postSecretDecisionMismatch(c)
		return
	}
	if isProposalRef(c.Param("id")) {
		a.dismissProposalDecision(c, actor, c.Param("id"))
		return
	}
	if a.decisionHooks().DecisionRoute(c.Param("id")) == decisionKindRelease {
		a.decisionHooks().DismissReleaseDecision(c, actor, c.Param("id"))
		return
	}
	if isActionAskRef(c.Param("id")) || isWorkflowDecisionRef(c.Param("id")) {
		// 老行动的提问、工作流的等待都没有「不需要了」：要么答复，要么终止这场行动（终止要在卡上二次确认）。
		c.JSON(http.StatusConflict, gin.H{"error": "decision_kind_mismatch"})
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 5*time.Second)
	defer cancel()
	if isOpsDecision(id) {
		d, linked, err := a.withdrawOpsDecisionTx(ctx, id, "", actor, a.decisionViaOfRequest(c), nil)
		if err != nil {
			code := opsFailureCode(err)
			switch code {
			case "ops_not_approver":
				c.JSON(http.StatusForbidden, gin.H{"error": code})
			case "ops_call_expired":
				c.JSON(http.StatusConflict, gin.H{"error": code})
			default:
				c.JSON(http.StatusInternalServerError, gin.H{"error": "request_unavailable"})
			}
			return
		}
		if linked {
			c.JSON(http.StatusOK, gin.H{"decision": a.decisionViewOf(d)})
			return
		}
	}
	d, found, err := a.decisions.GetDecision(ctx, actor, c.Param("id"))
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "request_unavailable"})
		return
	}
	if !found || (d.MachineID != "" && !a.ownsMachine(actor, d.MachineID)) {
		c.JSON(http.StatusNotFound, gin.H{"error": "not_found"})
		return
	}
	if !d.pending() {
		c.JSON(http.StatusConflict, gin.H{"error": "decision_not_pending", "decision": a.decisionViewOf(d)})
		return
	}
	d, _, err = a.finishDecision(ctx, actor, d.ID, decisionWithdrawn, "", decisionByUser, a.decisionViaOfRequest(c))
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "request_unavailable"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"decision": a.decisionViewOf(d)})
}

func (a *App) requireOwnerWebDecision(c *gin.Context) bool {
	if !a.isUserWebSession(c) {
		c.JSON(http.StatusForbidden, gin.H{"error": "decision_requires_owner_web"})
		return false
	}
	return true
}

// answerProposalDecision 是 POST /v1/decisions/:id/answer 对 cc_ 的分派：只有本人网页或精确手机应用用户委托身份能同意 / 不同意
// （daemon 票、其它委托票、远程凭据都拒，判据见 decision_identity.go；WS 那条路见 app.go 的 review.response）。
// 答复恰为「同意修改」才应用，其余都视为不同意（主持收到原文）；条件在申请之后被用户改过时同意转 stale，一条都不应用。
func (a *App) answerProposalDecision(c *gin.Context, actor, id, answer string) {
	if !a.requireDecisionUser(c) {
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 10*time.Second)
	defer cancel()
	res, err := a.answerCriteriaProposal(ctx, actor, id, answer, a.decisionViaOfRequest(c))
	switch {
	case errors.Is(err, errProposalNotFound):
		c.JSON(http.StatusNotFound, gin.H{"error": "not_found"})
		return
	case err != nil:
		c.JSON(http.StatusInternalServerError, gin.H{"error": "request_unavailable"})
		return
	}
	dv := a.proposalDecisionOf(res.Proposal)
	if !res.Changed || res.Proposal.Status != decisionAnswered {
		// 早就结束了（他端已答 / 已撤回 / 已到期），或答复的这一刻刚好过期：如实回现状。
		c.JSON(http.StatusConflict, gin.H{"error": "decision_not_pending", "decision": dv})
		return
	}
	c.JSON(http.StatusOK, gin.H{"decision": dv})
}

// dismissProposalDecision 是 POST /v1/decisions/:id/dismiss 对 cc_ 的分派：用户说「不需要了」，申请撤下，条件不动。
func (a *App) dismissProposalDecision(c *gin.Context, actor, id string) {
	if !a.requireDecisionUser(c) {
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 10*time.Second)
	defer cancel()
	res, err := a.finishProposal(ctx, actor, id, proposalActWithdraw, "", decisionByUser, a.decisionViaOfRequest(c))
	switch {
	case errors.Is(err, errProposalNotFound):
		c.JSON(http.StatusNotFound, gin.H{"error": "not_found"})
		return
	case err != nil:
		c.JSON(http.StatusInternalServerError, gin.H{"error": "request_unavailable"})
		return
	}
	dv := a.proposalDecisionOf(res.Proposal)
	if !res.Changed || res.Proposal.Status != decisionWithdrawn {
		c.JSON(http.StatusConflict, gin.H{"error": "decision_not_pending", "decision": dv})
		return
	}
	c.JSON(http.StatusOK, gin.H{"decision": dv})
}

// postDecisionRetry 重试一条用户已同意、但执行失败的审批卡（EF §E1）。
// 与 MCP 的 retry_decision 共用 retryApproval；不可重试的返回 409，让网页按码显示原因。
func (a *App) postDecisionRetry(c *gin.Context) {
	if !a.requireDecisionUser(c) {
		return
	}
	actor, err := a.resolveWebActor(c)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	out, err := a.retryApproval(c.Request.Context(), agentCredential{ID: "web:" + actor, Owner: actor}, c.Param("id"))
	if err != nil {
		status := http.StatusConflict
		switch err.Error() {
		case "decision_not_found":
			status = http.StatusNotFound
		case "invalid_arguments":
			status = http.StatusBadRequest
		}
		c.JSON(status, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, out)
}
