package relay

import (
	"context"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/textx"
	"github.com/lumenlanai/kite/wire"
)

// Historical external-decision IDs remain ineligible for session answers.
func isExternalRef(id string) bool { return strings.HasPrefix(id, "xd_") }

// Both user WebSocket and MCP consume the same atomic pending decision.
// The boolean is a receipt for this caller, not an observation that someone resolved it.
func (a *App) resolveSessionPermission(actor string, f wire.Frame) (bool, error) {
	var cmd wire.PermissionResponse
	if f.Decode(&cmd) != nil {
		return false, nil
	}
	if !cmd.Decision.Valid() {
		a.log.Warn("relay: 非法审批决定", zap.String("decision", string(cmd.Decision)))
		return false, nil
	}
	// 多租与 active-credential 守门都必须在 Resolve 之前：被拒的 allow
	// 不能把待决请求从 Inbox 抹掉，用户仍可在凭证恢复后重试或安全拒绝。
	pending, found := a.approvals.Peek(cmd.ReqID)
	if !found {
		a.log.Warn("relay: 审批回流找不到待决请求", zap.String("reqId", cmd.ReqID))
		return false, nil
	}
	if !a.ownsMachine(actor, pending.MachineID) {
		a.denyCrossTenant(actor, pending.MachineID, pending.Req.SessionID, "permission.response")
		return false, nil
	}
	if cmd.Decision.Allowed() {
		if pending.Req.SessionID != "" {
			if !a.sessionAccessibleTo(actor, pending.Req.SessionID) {
				a.denyCrossTenant(actor, pending.MachineID, pending.Req.SessionID, "permission.response")
				return false, nil
			}
			if !a.activeSessionExecutionAllowed(actor, pending.Req.SessionID, "permission.response") {
				return false, nil
			}
		} else if !a.activeMachineExecutionAllowed(actor, pending.MachineID, "permission.response") {
			return false, nil
		}
	}
	machineID, ok, err := a.approvals.Resolve(cmd.ReqID, cmd.Decision)
	if err != nil {
		a.log.Warn("approval resolution persistence failed", zap.Error(err))
		a.notifyActor(actor, wire.SessionError{MachineID: pending.MachineID, SessionID: pending.Req.SessionID, Code: "approval_resolution_save_failed"})
		return false, err
	}
	if !ok {
		a.log.Warn("relay: 审批回流在并发落定前已不存在", zap.String("reqId", cmd.ReqID))
		return false, nil
	}
	a.audit.Log(AuditEntry{
		Kind: AuditPermissionDecision, MachineID: machineID, Actor: actor,
		Detail: string(cmd.Decision),
	})
	a.routeToDaemon(machineID, f)
	// 审批落定后刷新 Inbox 与机群视图（待审批计数变化）。
	a.broadcastApproval()
	a.broadcastFleet()

	return true, nil
}

func (a *App) resolveSessionReview(actor string, f wire.Frame, via string, userAnswer ...bool) bool {
	// 用户答复评审：多租守门 → 出队 → 答案回流 daemon（唤醒阻塞的 MCP 调用）
	// → 各端 review.resolved 收卡 → 熄灯。
	//
	// F13：评审已是持久待决项——答复先落库（CAS，只认第一个答复），再由 finishDecision
	// 送回发问会话（发问那次调用已不在等时作为一条带来源标注的输入送进去）。会话已结束的待决项照样能答：
	// 派它的协调会话可能正等着这个答复。
	var cmd wire.ReviewAnswer
	if f.Decode(&cmd) != nil {
		return false
	}
	if isApprovalRef(cmd.ReqID) && (len(userAnswer) == 0 || !userAnswer[0]) {
		return false
	}
	if strings.TrimSpace(cmd.Answer) == "" {
		return false // 空答复不回流（agent 侧把空答按未批处理；此处直接拒收防误触）
	}
	if a.decisionHooks().DecisionRoute(cmd.ReqID) == decisionRouteContainer {
		return false
	}
	if isMCPChangeRef(cmd.ReqID) || isStorageDecision(cmd.ReqID) || strings.HasPrefix(cmd.ReqID, customAgentDecisionPrefix) {
		return false
	}
	if strings.HasPrefix(cmd.ReqID, "mr_") || strings.HasPrefix(cmd.ReqID, "mg_") {
		// 移除、合并电脑只走专门的确认入口：这里结了卡什么都不会执行。
		return false
	}
	if isViewRef(cmd.ReqID) {
		// 待看记录（vw_）不是提问：不能被答复，更不能往会话里注入文字。打开走打开服务。
		return false
	}
	if isExternalRef(cmd.ReqID) {
		// 外部待决（xd_）只认本人网页的 REST 答复（要当场换本人在场票回写产品）；WS、语音、远程凭据一律不收。
		return false
	}
	if isProposalRef(cmd.ReqID) {
		// 申请改条件（cc_）也不是提问：语音、委托短票、远程凭据都不能替用户同意。
		// 只有用户本人的网页（REST 答复、非委托的 WS review.response）会走 answerCriteriaProposal。
		return false
	}
	if a.decisionHooks().DecisionRoute(cmd.ReqID) == decisionRouteAgentKey {
		return false
	}
	if isOpsDecision(cmd.ReqID) {
		// 运维确认卡只由网页的确认接口答复：这里只会把卡答掉，调用本身仍没人同意，流程会停在那里。
		return false
	}
	if isFlowRunRef(cmd.ReqID) {
		// 运行确认卡只由确认接口答复。
		return false
	}
	if isPermissionAskRef(cmd.ReqID) {
		// 换权限的申请卡（ps_）：只有对话主人本人的网页能答（answerPermissionAsk）；WS、语音、委托短票、智能体都不行。
		return false
	}
	if a.decisionHooks().DecisionRoute(cmd.ReqID) == decisionKindSecret {
		// 密钥请求（sr_）不是提问：值只能由本人在密钥保管应用的嵌入框里粘贴，WS、语音、委托票、远程凭据都不能替用户答。
		return false
	}
	if strings.HasPrefix(cmd.ReqID, machineQuotaPrefix) || a.decisionHooks().DecisionRoute(cmd.ReqID) == ext.DecisionRoutePlugin {
		return false
	}
	p, found := a.reviews.Peek(cmd.ReqID)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	decision, decisionFound, decisionErr := a.decisions.GetDecision(ctx, actor, cmd.ReqID)
	if decisionErr != nil {
		a.log.Warn("relay: 评审答复查询待决项失败", zap.String("reqId", cmd.ReqID), zap.Error(decisionErr))
	}
	if decisionFound && !decision.pending() {
		return false // 已经结束（他端已答 / 已撤回 / 已到期）
	}
	if !found {
		if !decisionFound {
			a.log.Warn("relay: 评审答复找不到待决请求（已答 / 已超时撤销）", zap.String("reqId", cmd.ReqID))
			return false
		}
		p = PendingReview{Req: wire.ReviewRequest{ReqID: decision.ID, SessionID: decision.SessionID, Persistent: decision.Persistent}, MachineID: decision.MachineID}
	}
	// 多租守门在出队之前：非 owner 不得替他人评审，也不得借此把他人的待决评审出队。
	if p.MachineID != "" && !a.ownsMachine(actor, p.MachineID) {
		a.denyCrossTenant(actor, p.MachineID, p.Req.SessionID, "review.response")
		return false
	}
	if p.MachineID == "" && (!decisionFound || decision.Owner != actor) {
		return false
	}
	// 会话级 scope（同款）：grantee 不得替 grant 外会话答复（有会话锚定时）。
	if p.Req.SessionID != "" && a.sessionKnown(p.Req.SessionID) && !a.sessionAccessibleTo(actor, p.Req.SessionID) {
		a.denyCrossTenant(actor, p.MachineID, p.Req.SessionID, "review.response")
		return false
	}
	// 答复要送进一个还在跑的会话时，照旧过 active-credential 闸；会话已结束（持久待决项）只记答复。
	if a.sessionRunning(p.Req.SessionID) {
		if !a.activeSessionExecutionAllowed(actor, p.Req.SessionID, "review.response") {
			return false
		}
	} else if p.Req.SessionID == "" && p.MachineID != "" && !a.activeMachineExecutionAllowed(actor, p.MachineID, "review.response") {
		return false
	}
	if decisionFound {
		_, changed, err := a.finishDecision(ctx, actor, cmd.ReqID, decisionAnswered, cmd.Answer, decisionByUser, via)
		if err != nil {
			a.log.Warn("relay: 评审答复落库失败", zap.String("reqId", cmd.ReqID), zap.Error(err))
			return false
		}
		return changed
	}
	if _, ok := a.reviews.Resolve(cmd.ReqID); !ok {
		return false // 并发已被他端答走 / 刚过期：他端已收 resolved，此处静默
	}
	a.audit.Log(AuditEntry{
		Kind: AuditReviewResolve, MachineID: p.MachineID, SessionID: p.Req.SessionID,
		Actor: actor, Detail: "via=" + via + " " + textx.TruncForAudit(cmd.Answer),
	})
	out := wire.ReviewAnswer{ReqID: cmd.ReqID, SessionID: p.Req.SessionID, Answer: cmd.Answer}
	if rf, err := wire.NewFrame(wire.TypeReviewResponse, out); err == nil {
		a.routeToDaemon(p.MachineID, rf)
	}
	a.streamToWeb(p.Req.SessionID, wire.TypeReviewResolved, wire.ReviewResolved{
		ReqID: cmd.ReqID, SessionID: p.Req.SessionID, Status: wire.ReviewStatusAnswered, Answer: cmd.Answer,
	})
	a.broadcastFleet()

	return true
}

// sessionKnown 回答 relay 是否还认识这个会话（持久待决项可能比会话活得久）。
func (a *App) sessionKnown(sessionID string) bool {
	_, ok := a.sessions.Get(sessionID)
	return ok
}
