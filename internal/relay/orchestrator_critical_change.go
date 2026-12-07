package relay

import (
	"context"
	"strings"
	"time"

	"github.com/lumenlanai/kite/kit/agenttext"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

// ── 关键变更：问你 → 你批 → 领队亲自做 → 留痕──────────────────
//
// 三段缺一不可，少任何一段这条链就退回原样：
//
//	① 规划期：领队提示词里明写「关键变更不能排成普通执行节点」及两条出路
//	   （见 renderInitialPlanPrompt 里那一段）。撞墙才知道是最贵的学法。
//	② 执行期：真需要做时**停下来问**，用户在网页与手机上批准或拒绝（本文件）。
//	③ 执行者：批准之后由**领队亲自做**，不下派给执行体（本文件 + startUnattendedWorker）。
//
// 🔴 ②③ 是叠加不是替代。单独做③而没有②，等于把关的人从执行体换成另一个同样没人看着
// 的进程，红线就绕过去了。有了②之后③才成立——它收窄的是「谁动手」：
// 执行体那一档**是领队临时挑的**（同日两场行动里它给 opencode 指过 nemotron-3-ultra-free、
// big-pickle、deepseek-v4-flash 这些免费/低成本模型），而领队是用户在设置里定下来的那一个。
// 把 force push、发版交给一个临时挑的低档执行体，用户当然不放心。

// criticalChangeSubjectID 是一张工单在授权键里的身份。
//
// 🔴 **只此一处**。 上线后 owner 在生产上点了「我批准」而那一步一个字都没往前走
// （行动 ap_d84bfc11），根因就是落库那一头与查询那一头各算了一把键。这里同理：属于计划的
// 工单按节点算（同一步的重试与返工落在同一把授权上），委托工单没有节点、按工单自己算——
// 两个分支写在同一个函数里，问话、查询、消费、清扫四条路才不可能算出不同的键。
func criticalChangeSubjectID(order WorkOrder) string {
	if id := strings.TrimSpace(order.PlanNodeID); id != "" {
		return id
	}
	return strings.TrimSpace(order.ID)
}

// criticalChangeGrantKey 是这把授权的键——**只由关键变更那个子集算出**。
//
// 这个函数是本版头号缺陷的落点。 上线后 owner 在生产上
// 点了「我批准，去做」，而那一步一个字都没往前走（行动 ap_d84bfc11）：
//
//	落库那一头按**问话参数里的 scopes**算键 —— params["scopes"] 写的是 critical 子集
//	                                          → "destructive"
//	查询那一头按**节点声明的全集**算键     —— actionScopesKey(node.ActionScopes)
//	                                          → "destructive,readOnly,vcsPush,workspaceWrite"
//
// 两个键永远不相等，FindActionScopeGrant 永远落空，于是每一轮推进都判「还没批准」
// 并重新发问。点多少次都一样。
//
// 键取**关键变更子集**而不是全集，理由是语义的：用户点头的就是那几项——界面上给他看的
// 是「正式发布（合入主干、打标签）」「撤不回来的改动」，不是 readOnly 与 workspaceWrite。
// 用全集当键，等于把一件用户根本没看到的事情写进他那次点头的定义里。
//
// 非关键的那些动作面另有判据（NonCriticalMissingScopes，见 startUnattendedWorker），
// 不靠这把键代管。
func criticalChangeGrantKey(scopes []string) string {
	return actionScopesKey(wire.CriticalActionScopes(scopes))
}

// 云鸢自己发问用的码。界面按码查文案（中英各一份），云鸢这边一个字的正文都不出。
const (
	// actionApproveQuestionCritical 是那条授权请求：「这一步要在 X 上做 Y，批不批？」
	actionApproveQuestionCritical = "action.approve.critical"

	actionApproveOptionGrant = "action.approve.grant"
	actionApproveOptionDeny  = "action.approve.deny"
)

// nonCriticalScopeBlock 判「拿到关键变更的授权之后，这一组里还有没有别的过不去的动作面」。
//
// 它收的是**已经算好的 missing 列表**而不是原始动作面，理由是可验证性：
// 词表此刻还长不出「非关键但无人值守拿不到」的项（那个补集恰好只有关键变更四项），
// 于是从真实入参出发的用例永远命中不了这条分支——一条永远走不到的路等于没写。
// 收 missing 列表，回归就能拿一个虚构的项做对照，把「用户点头的是发布、放行的却是别的」
// 这件事真的验一遍。
//
// 空列表是常态，返回 blocked=false。
func nonCriticalScopeBlock(missing []string) (code, message string, blocked bool) {
	if len(missing) == 0 {
		return "", "", false
	}
	return "unattended_scope_not_granted",
		"这一步还要做的事（" + strings.Join(missing, "、") +
			"）不在你批准的那几项里，无人值守也拿不到。", true
}

// recordCriticalChangeDecision 把用户的表态落成持久事实。
//
// 返回是否真的落下了一条新表态：重复点击是幂等的（PutActionScopeGrant 不改写既有表态）。
func (a *App) recordCriticalChangeDecision(
	ctx context.Context,
	owner string,
	project ActionProject,
	nodeID string,
	scopes []string,
	decision string,
) bool {
	grant, err := a.actionRuntime.PutActionScopeGrant(ctx, ActionScopeGrant{
		Owner: owner, ProjectID: project.ID, NodeID: nodeID,
		Scopes: scopes, Decision: decision,
		DecidedBy: owner, DecidedAt: time.Now().UTC(),
	})
	if err != nil {
		a.log.Warn("relay: 关键变更表态落库失败",
			zap.String("project", project.ID), zap.String("node", nodeID), zap.Error(err))
		return false
	}
	kind := AuditActionScopeApprove
	if decision == ActionScopeGrantRejected {
		kind = AuditActionScopeDeny
	}
	// 🔴 审计要答得出「谁批的、批了什么、什么时候」。凭据与内部字段一个都不进——
	// 这里只有动作面码、行动与步骤的 id。
	a.audit.Log(AuditEntry{
		Kind: kind, Actor: owner,
		MachineID: project.OrchestratorSnapshot.MachineID,
		Target:    project.ID + "/" + nodeID,
		Result:    "ok",
		Detail:    "scopes=" + strings.Join(grant.Scopes, ","),
	})
	return true
}

// criticalChangeLeadTarget 是「批准之后谁来动手」。
//
// 答案只有一个：**用户在设置里定下来的那一档领队**（机器 / 智能体 / 模型 / 思考深度都取它）。
//
// owner 的原话：「执行的子智能体有可能是低成本智能体，发布这类重大事项交给它用户不一定
// 放心，所以哪怕用户同意也应该由领队亲自进行发布操作。」这一条成立且不可省——
// 执行体那一档是领队临时挑的，而领队那一档经过用户选择。
func criticalChangeLeadTarget(project ActionProject) (machineID, agent string) {
	return strings.TrimSpace(project.OrchestratorSnapshot.MachineID),
		strings.TrimSpace(project.OrchestratorSnapshot.Agent)
}

// criticalChangeGoesToLead 报告这张工单是不是「批准过的关键变更、且要落到领队那一档」。
//
// 🔴 它是 C4 那条不变量的落点：把关键变更下派给执行体必被拦。
// 判据不是「谁调用的」，而是**工单的目标是不是领队那一档**——领队自己也不能借这条路
// 把活转手派给一个临时挑的执行体。
func criticalChangeGoesToLead(project ActionProject, order WorkOrder) bool {
	machineID, agent := criticalChangeLeadTarget(project)
	if machineID == "" || agent == "" {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(order.TargetMachine), machineID) &&
		strings.EqualFold(strings.TrimSpace(order.TargetAgent), agent)
}

// criticalChangeGateForOrder 是派发前的最后一道：一张声明了关键变更的工单能不能起跑。
//
// 三条判据全过才放行，任何一条不过都拒：
//
//	① 有一把**没用掉**的批准，键完全对上（这一场 × 这一步 × 这一组动作面）；
//	② 目标是领队那一档（不是执行体）；
//	③ 这一刻把它消费掉（CAS，只能成功一次）。
//
// 🔴 ①单独不够（AC-5：没有授权时领队自己也做不了关键变更，它不得成为绕过人拍板的
// 新通道）；②单独也不够（那只是把没人看着的进程换了一个）。
func (a *App) criticalChangeGateForOrder(
	ctx context.Context,
	owner string,
	project ActionProject,
	order WorkOrder,
) (code, message string, ok bool) {
	critical := wire.CriticalActionScopes(order.ActionScopes)
	if len(critical) == 0 {
		return "", "", true
	}
	key := criticalChangeGrantKey(order.ActionScopes)
	nodeID := criticalChangeSubjectID(order)
	grant, found, err := a.actionRuntime.FindActionScopeGrant(
		ctx, owner, project.ID, nodeID, key,
	)
	if err != nil || !found ||
		grant.Decision != ActionScopeGrantApproved || !grant.ConsumedAt.IsZero() {
		return "unattended_needs_human",
			"这一步要做的事需要你本人拍板（" + strings.Join(critical, "、") +
				"），还没有拿到你的授权。", false
	}
	if !criticalChangeGoesToLead(project, order) {
		// 批准过，但这张单要派给执行体——拒。这不是多余的谨慎：用户点头的前提是
		// 「由那一档领队来做」，换个人做就不是他批的那件事了。
		return "critical_change_not_lead",
			agenttext.T(agenttext.ZH, "d1.legacy.critical_owner", nil), false
	}
	consumed, err := a.actionRuntime.ConsumeActionScopeGrant(
		ctx, owner, project.ID, nodeID, key, time.Now().UTC(),
	)
	if err != nil || !consumed {
		// 并发下只有一个能消费成功，剩下的看到 false——那正是「批准之后只能做一次」。
		return "unattended_needs_human",
			"这一步的授权已经用过了，再做一次需要你重新拍板。", false
	}
	a.audit.Log(AuditEntry{
		Kind: AuditActionScopeExecute, Actor: owner,
		MachineID: order.TargetMachine,
		Target:    project.ID + "/" + nodeID,
		Result:    "ok",
		Detail: "scopes=" + strings.Join(critical, ",") +
			" · agent=" + order.TargetAgent + " · workOrder=" + order.ID,
	})
	return "", "", true
}

// criticalChangePermissionMode 是批准之后那一次调用的放行档。
//
// 用 fullAccess，理由是**准确**而不是宽松：关键变更那四项（发布 / 生产投放 / 凭据 /
// 不可逆操作）按定义就发生在工作区之外——打 tag、推 main、连生产、动凭据，
// 没有一件是 workspaceWrite 档做得了的。给一个做不成这件事的档位，等于把「批准了」
// 又变成一次断头路，只是这次断在更靠后的地方，而用户已经点过头了。
//
// 收窄它的不是档位，是**前面那三道**：用户点过头、只对这一步这一组动作面、只能用一次。
func criticalChangePermissionMode() string { return "fullAccess" }
