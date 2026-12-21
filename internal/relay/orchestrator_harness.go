package relay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/kit/textx"
	"github.com/lumenlanai/kite/notify"
	"github.com/lumenlanai/kite/wire"
)

// Shared legacy readback and headless invocation bookkeeping. Automatic orchestration is retired.

// listActionWorkOrders 读这场行动的全部工单；读不到就当没有（调用方按「没有工单」处理，不猜）。
func (a *App) listActionWorkOrders(ctx context.Context, owner string, project ActionProject) []WorkOrder {
	orders, err := a.actionRuntime.ListWorkOrders(ctx, owner, project.ID, 1000)
	if err != nil {
		return nil
	}
	return orders
}

// verifyActionPlanNodes 校验节点与工单是否同步，**不推断**。
//
// 🔴 它的前身 syncActionPlanNodes 每轮从「该节点最新一张工单」把节点状态推导一遍，
// 仓储在改工单的同一事务里回写绑定节点，
// 这里只剩两件事：
//  1. 绑定了工单的节点，状态与映射表不符 → 脱节（存量数据、或某条没走仓储的路）：Warn + 自愈一次；
//  2. 在跑却没绑定工单的节点 → 存量数据：有非终态的单就重新绑上，没有就放回待办。
//
// 正常路径上这里**零回写**——回归里对此有断言。
func (a *App) verifyActionPlanNodes(
	ctx context.Context,
	owner string,
	project ActionProject,
	nodes []ActionPlanNode,
	orders []WorkOrder,
) []ActionPlanNode {
	byID := make(map[string]WorkOrder, len(orders))
	latestByNode := make(map[string]WorkOrder, len(orders))
	for _, order := range orders {
		byID[order.ID] = order
		if order.PlanNodeID == "" {
			continue
		}
		if previous, exists := latestByNode[order.PlanNodeID]; !exists || order.CreatedAt.After(previous.CreatedAt) {
			latestByNode[order.PlanNodeID] = order
		}
	}
	now := time.Now().UTC()
	out := make([]ActionPlanNode, 0, len(nodes))
	for _, node := range nodes {
		if node.WorkOrderID != "" {
			order, found := byID[node.WorkOrderID]
			if !found || order.PlanNodeID != node.ID {
				out = append(out, node)
				continue
			}
			step, apply := planNodeStateForOrder(order)
			if !apply || step.state == node.State {
				out = append(out, node)
				continue
			}
			a.log.Warn("relay: 计划节点与它的工单脱节，按工单自愈一次",
				zap.String("project", project.ID), zap.String("node", node.ID),
				zap.String("workOrder", order.ID), zap.String("orderState", order.State),
				zap.String("nodeState", node.State), zap.String("want", step.state))
			out = append(out, a.repairPlanNode(ctx, owner, project, node, step, order.ID, now))
			continue
		}
		if node.State != ActionPlanNodeDispatching && node.State != ActionPlanNodeRunning {
			out = append(out, node)
			continue
		}
		latest, exists := latestByNode[node.ID]
		if exists && !actionWorkOrderTerminal(latest.State) {
			step, apply := planNodeStateForOrder(latest)
			if apply {
				a.log.Warn("relay: 在跑的计划节点没有绑定工单，重新绑到它最新那张单上",
					zap.String("project", project.ID), zap.String("node", node.ID),
					zap.String("workOrder", latest.ID))
				out = append(out, a.repairPlanNode(ctx, owner, project, node, step, latest.ID, now))
				continue
			}
		}
		a.log.Warn("relay: 在跑的计划节点名下没有任何未结的工单，放回待办",
			zap.String("project", project.ID), zap.String("node", node.ID))
		out = append(out, a.repairPlanNode(ctx, owner, project, node,
			planNodeLockstep{state: ActionPlanNodePending, unbind: true}, "", now))
	}
	return out
}

// repairPlanNode 把一处脱节按映射表的结论写回去；写不回去（迁移表不允许）就原样留着、只记日志。
func (a *App) repairPlanNode(
	ctx context.Context,
	owner string,
	project ActionProject,
	node ActionPlanNode,
	step planNodeLockstep,
	workOrderID string,
	now time.Time,
) ActionPlanNode {
	var updated ActionPlanNode
	var err error
	if step.unbind {
		updated, err = a.actionRuntime.ResetActionPlanNode(ctx, owner, project.ID, node.ID, now)
	} else {
		updated, err = a.actionRuntime.UpdateActionPlanNodeState(
			ctx, owner, project.ID, node.ID, step.state, workOrderID, now,
		)
	}
	if err != nil {
		a.log.Warn("relay: 计划节点自愈失败，原样留着",
			zap.String("project", project.ID), zap.String("node", node.ID),
			zap.String("from", node.State), zap.String("to", step.state), zap.Error(err))
		return node
	}
	return updated
}

// syncWorkOrderRunOptionsFromPlan 让下一次尝试用上**计划里现在写的**模型与思考深度。
//
// 重试从工单重建派发（见 WorkOrder.Model 的注释：「重试与等到名额后补派
// 都从工单重建，留一份在这里就不必回头再查一次计划节点」）。那份缓存对「同一次安排里
// 重来一遍」是对的，但它把**领队改主意**这条路堵死了：
//
// 2026-08-25 生产实况：n01 交给 gpt-5.6-luna（用户设的默认快模型）做一件要读六篇文档、
// 核对整仓的活，连着两轮被同一个理由打回。领队就算在新一版计划里把这一步改成 sol，
// 那张工单也照旧按 luna 跑——换了等于没换。
//
// 所以重试之前回头看一眼计划：节点上的取值变了就带上新的。没变、读不到、没有计划的
// 工单（委托任务、历史数据）一律原样放过——这条路只负责「计划改了要跟上」，不负责别的。
//
// 「节点上没写」不是「领队要清空」，不能拿空值去覆盖工单。
//
// 节点的 Model/Effort 只有领队显式指定时才有值；没指定就是空，而工单上那一份是派发时
// resolveActionRunOptions 按目标策略**解析出来**的实跑取值。上一版不分这两种情形，
// 于是「节点为空」被当成「改成了空」写回工单——
//
// 2026-09-04 实际运行验证（ap_a350fe65 / wo_a60d92b7）：第一次尝试 model=gpt-5.6-luna
// effort=xhigh（派发策略给的执行体档），领队打回返工后工单的 model/effort 被清成空串，
// argv 里再没有 `-c model=`，codex 落回**本机默认档 gpt-5.6-sol**（用户的领队档）实跑：
// 记账与实跑对不上（违 C8）、执行体档跑成了领队档（违派发策略、计费翻倍）、
// 界面那一行不再显示模型。
//
// 判据因此从「值不一样就跟上」收窄成「**领队真的写了一个不同的值**才跟上」。
func (a *App) syncWorkOrderRunOptionsFromPlan(
	ctx context.Context,
	owner string,
	order WorkOrder,
) WorkOrder {
	if a.actionRuntime == nil || order.PlanNodeID == "" {
		return order
	}
	_, nodes, found, err := a.actionRuntime.GetActionPlan(ctx, owner, order.ProjectID, 0)
	if err != nil || !found {
		return order
	}
	for _, node := range nodes {
		if node.ID != order.PlanNodeID {
			continue
		}
		// 节点没写的那一项保持工单原值：那是派发时按目标策略解析出来的实跑取值，
		// 不是一个「等着被清掉」的旧值。只有领队显式写了、且与现值不同，才算改主意。
		// 工单与计划节点里可能是 0.51 之前存下的原值：先各自换成键再比较，只有领队真的写了不同的值才跟上。
		orderModel, _ := a.readStoredModel(ctx, owner, order.TargetMachine, order.TargetAgent, order.Model)
		nextModel, nextEffort := orderModel, order.Effort
		if planned := strings.TrimSpace(node.Model); planned != "" {
			nextModel, _ = a.readStoredModel(ctx, owner, order.TargetMachine, order.TargetAgent, planned)
		}
		if planned := strings.TrimSpace(node.Effort); planned != "" {
			nextEffort = planned
		}
		if nextModel == orderModel && nextEffort == order.Effort {
			return order
		}
		next := order
		next.Model = nextModel
		next.Effort = nextEffort
		// 上一次的「这一项没生效」是对上一次取值的结论，换了取值就不再成立。
		next.UnappliedOptions = nil
		updated, updateErr := a.actionRuntime.UpdateWorkOrder(ctx, next)
		if updateErr != nil {
			if !errors.Is(updateErr, errActionRuntimeConflict) {
				a.log.Warn("relay: 重试前同步计划里的模型与思考深度失败",
					zap.String("workOrder", order.ID), zap.Error(updateErr))
			}
			return order
		}
		a.log.Info("relay: 这一步换了模型或思考深度再来一次",
			zap.String("workOrder", order.ID),
			zap.String("model", updated.Model), zap.String("effort", updated.Effort))
		return updated
	}
	return order
}

// actionDispatchRound 是**一轮**派发的账：这一轮真的派出去几个，以及没派出去的在等什么。
//
// 它存在只为一件事：**一个派不出去的节点，不该把整场行动按进等待**。
//
// 2026-09-03 生产实撞（行动 ap_b183c1fa）：mac 节点每 20 秒撞一次「那台机器上没有这个目录」，
// 每撞一次就把行动按回「等待资源」并让退避翻一倍；而同一场里本机那张已经排好队的返工工单
// 完全可以开跑——它被行动级的退避挡在外面，饿了 4 分多钟，直到我手工暂停再继续才动。
//
// 记账延后到一轮结束：这一轮只要有一步真的派出去了，这场行动就是在跑，不进等待。

// actionRunsOnLegacyLeadSession 报告这场行动是不是仍挂着一把**真的**领队 PTY。
//
// 🔴 不能直接看 OrchestratorSessionID 非不非空：委托任务把它的决策路由标识也放在这个字段上
// （见 delegateTaskDecisionSessionID）。只看非空的话，managed 委托建出来的行动会被当成
// 存量行动，harness 从此不再推进它——领队的钱花了、计划也出来了，一个节点都派不出去，
// 而调用方按契约「不要重试」一直等下去。
func actionRunsOnLegacyLeadSession(project ActionProject) bool {
	id := project.OrchestratorSessionID
	return id != "" && !strings.HasPrefix(id, delegateDecisionSessionPrefix)
}

// actionDispatchReasonTransient 报告某条拒绝码是不是**此刻不行、待会儿就行**。
//
// 🔴 这两类必须分开。「机器离线 / 额度到阈值 / 并发到上限 / 不在排期窗口 / 起动冷却」
// 说的是**现在派不出去**；「目标被策略禁用 / 智能体没装 / 交不回结果」说的是**这个目标不行**。
// 混成一类的后果是前者被当成后者：领队机 daemon 升级重启 30 秒、或者另一场行动正占着名额，
// 整批节点就会被一次性写成「未完成」，界面还不给原因——一次半分钟的抖动，
// 足以把一整批本该在排队的工作报废掉。
func actionDispatchReasonTransient(reason string) bool {
	if dispatchConcurrencyReason(reason) {
		return true
	}
	switch reason {
	case ActionDispatchMachineOffline,
		ActionDispatchOutsideSchedule,
		ActionDispatchQuotaThreshold,
		ActionDispatchQuotaStale,
		ActionDispatchQuotaUnavailable,
		ActionDispatchAccountUnconfirmed,
		ActionDispatchDecisionRequired,
		ActionDispatchCooldown,
		// 工作区被本行动的另一步占着：占它的那一步做完就轮到了。
		ActionDispatchWorkspaceBusy:
		return true
	default:
		return false
	}
}

// actionPlanTargetPick 是一个**此刻看起来可用**的候选：目标本身，加它在这一刻的资源快照
// （派发要用快照上的束策略取值——模型、思考深度）。

// 一轮推进里最多真派几个候选。
//
// 有上界，但不能是 1。每次尝试都会建一张工单再作废它，试太多既吵又慢；
// 而只试一个，就等于「第一个候选不行 = 这一步做不成」——生产上那场行动正是这么死的：
// 第一个候选是另一台机器上并不存在的路径。三个足够覆盖「推荐 + 两个降级」的常见形状。

// 数一个节点建过几张工单时扫多少张。行动的工单总数本就有上界（步数 × 重试上限），
// 这个数留足余量。

// validateLeadPlanCodeProjects 拦下「填了一个不存在的工作目录 id」。
//
// 🔴 早拦一轮省的不是一次校验，是**一整轮领队调用加一次派发**：id 编错时这一步会在派发那一刻
// 落 workspace_unreachable，而领队要到下一次评估（生产上 4–14 分钟一次）才知道。
// 校验期拒掉，重试那一轮的提示词里就带着这句话。
func (a *App) validateLeadPlanCodeProjects(
	ctx context.Context,
	owner string,
	proposal leadPlanProposal,
) error {
	if a.codeProjects == nil {
		return nil
	}
	checked := make(map[string]bool, 4)
	for _, spec := range proposal.Nodes {
		id := strings.TrimSpace(spec.CodeProjectID)
		if id == "" || checked[id] {
			continue
		}
		checked[id] = true
		if _, found, err := a.codeProjects.GetProject(ctx, owner, id); err != nil {
			// 查不动库不是领队的错：放行，派发那一刻还会再判一次。
			return nil
		} else if !found {
			return fmt.Errorf(
				"节点 %s 填的 codeProjectId「%s」不在这个账号登记过的工作目录里。"+
					"只能从上面那份清单里原样挑一个；清单里没有你要的那个仓库，"+
					"就把 codeProjectId 留空（用这场行动默认的目录），"+
					"并在 objective 里说清需要用户先登记它",
				strings.TrimSpace(spec.ID), id,
			)
		}
	}
	return nil
}

// forgetNodeWorkspaceUnreachable 忘掉**这一场行动**记下的全部「那台机器上没有这个目录」
//
// 🔴 这条记忆只增不减是个陷阱：界面对它给的出路之一就是「让用户先把仓库放上去」，
// 而用户照做之后，同一步在同一台机器上仍然派不出去——他做了被告知该做的事，
// 界面却没有任何变化。谁让这条记忆产生，谁就得让它有被推翻的机会。
//
// 换目标机、换工作目录都算「现场变了」：重新问一次那台机器，比替它记着一个旧答案好。
func (a *App) forgetNodeWorkspaceUnreachable(projectID string) {
	if projectID == "" {
		return
	}
	prefix := projectID + "\x00"
	a.nodeWorkspaceUnreachable.Range(func(key, _ any) bool {
		if text, ok := key.(string); ok && strings.HasPrefix(text, prefix) {
			a.nodeWorkspaceUnreachable.Delete(key)
		}
		return true
	})
}

// forgetNodeWorkspaceUnreachableOnMachine 忘掉**这台机器**上的那些记忆：
// 用户刚在它上面登记了一个工作目录，之前「没有」的答案就此过期。
func (a *App) forgetNodeWorkspaceUnreachableOnMachine(machineID string) {
	if machineID == "" {
		return
	}
	suffix := "\x00" + machineID
	a.nodeWorkspaceUnreachable.Range(func(key, _ any) bool {
		if text, ok := key.(string); ok && strings.HasSuffix(text, suffix) {
			a.nodeWorkspaceUnreachable.Delete(key)
		}
		return true
	})
}

// discardUndispatchedWorkOrder 把一张「建出来了但没能派出去」的工单收干净。
//
// 工单作废 + 节点退回待办，两件事都做不成时至少要留下一条查得到的日志——
// 最坏的结局不是失败，是一场看起来还在进行、实际谁都不会再推它一下的行动。
func (a *App) discardUndispatchedWorkOrder(
	ctx context.Context,
	owner, projectID string,
	order WorkOrder,
	cause error,
) {
	now := time.Now().UTC()
	a.log.Warn("relay: 行动节点派发失败，作废工单并退回待办",
		zap.String("project", projectID), zap.String("node", order.PlanNodeID),
		zap.String("workOrder", order.ID), zap.String("machine", order.TargetMachine),
		zap.String("agent", order.TargetAgent),
		zap.String("code", actionToolErrorCode(cause)), zap.Error(cause))
	// 作废要按**当前**那一行改，不能拿调用方手里那份快照去改。
	//
	// 手里这份是 CreateWorkOrder 刚返回的（queued，修订号 N）。而派发路上资源认领已经
	// 原子地把它推进了 dispatching 并把修订号顶到 N+1——TryAcquireClaim 只改库里那一行，
	// 不回填调用栈上的这份。于是这里的 CAS 必然撞冲突，作废**每一次都失败**，
	// 只留下一行 Warn。
	//
	// 2026-08-28 实际运行验证（行动 ap_128d2ea4 的 n2，动作面带 production 被硬拒）：
	// 工单从 03:41:15 起永远停在 dispatching。它带来的不是一条脏数据，是整场行动的死锁——
	// syncActionPlanNodes 按工单事实把节点回写成 dispatching（那是对的），
	// 于是 harness 每一轮都认为「还有一步在跑」，`running == len(pending)` 永远不成立，
	// **领队再也不会被唤起做评估**：后来 ui_handoff 失败了 52 分钟没人管、
	// 重拆时这个僵尸又被 retainInFlightActionPlanNodes 当成「还在跑的步骤」接进新一版计划，
	// 界面上写着「正在安排 1h16m」。一处 CAS 冲突，三条阻断级现象。
	//
	// 读回来再改：认领已经把它推进 dispatching 也照样作废得掉
	// （dispatching → cancelled 是允许的迁移）。已经进了终态或已经跑起来的就别动——
	// 那说明有别的路径接手了，后写的那一条只会把真正的原因盖掉。
	current, found, err := a.actionRuntime.GetWorkOrder(ctx, owner, order.ID)
	if err != nil || !found {
		// 🔴 读不到就**什么都不写**。
		//
		// 拿手上那份旧快照去写，正是这个函数刚修掉的那个 bug：修订号对不上，CAS 必然冲突，
		// 而随后那句「节点退回待办」还会成功——于是节点说 pending、工单说 dispatching，
		// 两边不一致。下一轮对账会重新读到工单并自愈，交给它就好。
		a.log.Warn("relay: 作废未派出的工单前读不到它，本轮不动它",
			zap.String("workOrder", order.ID), zap.Error(err))
		return
	}
	switch current.State {
	case WorkOrderQueued, WorkOrderDispatching:
		// 带上理由：discard = 没派出去、这一步要重来。仓储据此在同一事务里
		// 把节点放回待办并解绑——此前这里另写一遍节点，写漏或写错就是一个僵尸节点。
		current.State = WorkOrderCancelled
		current.CancelReason = WorkOrderCancelDiscard
		if _, updateErr := a.actionRuntime.UpdateWorkOrder(ctx, current); updateErr != nil {
			a.log.Warn("relay: 作废未派出的工单失败",
				zap.String("workOrder", order.ID), zap.String("state", current.State),
				zap.Error(updateErr))
		}
	default:
		// 已经在跑或已进终态：不是「没派出去」，交给它自己那条路结算。
		a.log.Warn("relay: 未派出的工单已被别的路径接手，不再作废",
			zap.String("workOrder", order.ID), zap.String("state", current.State))
		return
	}
	_ = now
}

// actionWorkerDispatchPayload 组「派这张工单」的启动意图载荷。
//
// 首次派发与公平队列续派**必须用同一份**。
//
// 启动意图的摘要由载荷里的 prompt / task_kind / read_only / git_ref / exclusive_resources
// 算出，而 relay 会拿它与工单上记着的那一份比对——对不上就判
// `dispatch_intent_conflict`「同一 WorkOrder 已接受不同的启动意图」，这张单从此再也派不出去。
//
// 两处各写各的时，差异藏在一个字段上：首次用 `node.Objective`，续派用 `order.Objective`，
// 而后者是 actionPlanNodeBriefedObjective(node)（把步骤名拼在正文前）——两个哈希必然不同。
// 后果是**每一张排过队的工单都续不上跑**：等名额、返工重排、relay 重启后的续跑，全走这条路。
// 2026-08-23 实验场实证：返工重排后的工单每 20 秒撞一次，一直撞到人工介入。
//
// 所以「一致」不靠两处各自小心，靠这一个函数。
func actionWorkerDispatchPayload(order WorkOrder, taskKind string) map[string]any {
	if strings.TrimSpace(taskKind) == "" {
		taskKind = order.ResourcePlan.TaskKind
	}
	requestedGitRef := order.ResourcePlan.RequestedGitRef
	if requestedGitRef == "" {
		requestedGitRef = order.ResourcePlan.GitRef
	}
	payload := map[string]any{
		"work_order_id": order.ID,
		// 工单上的正文，不是节点原文——见函数注释。
		"prompt":              order.Objective,
		"task_kind":           taskKind,
		"read_only":           order.ResourcePlan.ReadOnly,
		"git_ref":             requestedGitRef,
		"exclusive_resources": order.ResourcePlan.ExclusiveResources,
	}
	// 幂等键只有在工单已经记过一次派发时才带：首次派发由 spawnActionWorker 自己补默认值，
	// 这里硬塞一个会让「第一次」和「续派」记下不同的键。
	if order.ResourcePlan.DispatchIdempotencyKey != "" {
		payload["idempotency_key"] = order.ResourcePlan.DispatchIdempotencyKey
	}
	return payload
}

// actionWorkerDefaultTaskKind 是节点没标类别时，报给资源层的兜底类别。
//
// 它只用在工单的资源计划上（那一栏历来非空），**不参与擅长 / 避免匹配**——
// 匹配走 actionPlanNodeTaskKind，节点没标就是没标。

// maxTaskKindWordRunes 是一个「类别词」最长能有多长。
//
// 12 字够写下「长周期完整规划」「高频短小任务」「文档与说明」这类说法；
// 一整句交代放不下——生产上那条是「只要不是太复杂的任务都能胜任」（14 字），
// 它是用户写给自己看的一句话，不是一个可选项。两者正是要区分的东西。
//
// 🔴 这条尺子只决定「摊不摊给领队当选项」与「存不存进类别位」。用户写的话一个字都没丢，
// 「擅长 / 避免」的匹配照旧按原文走。
const maxTaskKindWordRunes = 12

// redoNodeIDsFromProposal 取出领队点名要重做的节点 id。
//
// 只认这个字段：标题改了、objective 改了、summary 里写了「打回」，都不算——
// 那些都是人读得懂而机器判不出的表达，而这一步要不要重跑是个二选一的事实。
func redoNodeIDsFromProposal(proposal leadPlanProposal) map[string]bool {
	redo := make(map[string]bool, len(proposal.Nodes))
	for _, spec := range proposal.Nodes {
		if spec.Redo {
			if id := strings.TrimSpace(spec.ID); id != "" {
				redo[id] = true
			}
		}
	}
	return redo
}

func planNodesFromProposal(proposal leadPlanProposal) []ActionPlanNode {
	nodes := make([]ActionPlanNode, 0, len(proposal.Nodes))
	for _, spec := range proposal.Nodes {
		// 领队说不做了的那一步，就地落终态。
		//
		// 它绝不能以 pending 的形态进计划：那样它照旧会被派发闸看到，照旧会因为
		// 动作面停下来问用户要授权——为一件什么都不做的事要用户签字（生产实撞两次）。
		state := ActionPlanNodePending
		scopes := wire.NormalizeActionScopes(spec.ActionScopes)
		if spec.Skip {
			state = ActionPlanNodeSkipped
			// 跳过的步骤什么都不动：留着动作面只会让下游继续把它当成一件要做的事。
			scopes = nil
		}
		nodes = append(nodes, ActionPlanNode{
			ID: spec.ID, Title: spec.Title, Objective: spec.Objective,
			AcceptanceCriteria: spec.AcceptanceCriteria,
			ConcurrencySafe:    spec.ConcurrencySafe,
			Model:              strings.TrimSpace(spec.Model),
			Effort:             strings.TrimSpace(spec.Effort),
			Attended:           spec.Attended,
			ActionScopes:       scopes,
			// 类别位只收类别词：领队把一整句「擅长」原话挑过来时，
			// 存进去的就不是任务类别了。留空是允许的，也不影响这一步被派出去。
			TaskKind:      normalizeActionTaskKind(spec.TaskKind),
			CodeProjectID: strings.TrimSpace(spec.CodeProjectID),
			// 领队一直在声明它，这一版才真的记下来——
			// 收报告那一层要据它判断「这份评审结论算不算数」。
			IndependentReview:  spec.IndependentReview,
			RecommendedTargets: spec.RecommendedTargets,
			FallbackTargets:    spec.FallbackTargets,
			DependsOn:          spec.DependsOn,
			State:              state,
		})
	}
	return nodes
}

// skipNodeIDsFromProposal 取出领队点名不做了的节点 id。
//
// 与 redo 同一条纪律：只认这个字段。改标题、在 objective 里写「记为 SKIP」都不算——
// 那些是人读得懂而机器判不出的表达，而这一步做不做是个二选一的事实。
func skipNodeIDsFromProposal(proposal leadPlanProposal) map[string]bool {
	skip := make(map[string]bool, len(proposal.Nodes))
	for _, spec := range proposal.Nodes {
		if spec.Skip {
			if id := strings.TrimSpace(spec.ID); id != "" {
				skip[id] = true
			}
		}
	}
	return skip
}

func leadOutcomeOf(err error) string {
	switch {
	case err == nil:
		return LeadInvocationOutcomeOK
	case errors.Is(err, errLeadPlanConflict):
		return LeadInvocationOutcomePlanConflict
	case errors.Is(err, errHeadlessLeadStopped):
		// 被用户打断的一轮不是失败。领队是只读档，作废一次尚未返回的
		// 调用没有副作用要回滚——只是白花一次调用。记成失败会吃掉重试预算，打断两次之后
		// 行动就会跳出来问「领队是不是用不了」，而领队好得很，是用户自己按的停。
		return LeadInvocationOutcomeSkipped
	default:
		return LeadInvocationOutcomeFailed
	}
}

// leadReasonCodeOf 把一次失败翻成**稳定原因码**，与审计里那套码同源。
//
// 成功与「用户按停」都没有原因可说：前者没失败，后者不是失败。
func leadReasonCodeOf(err error) string {
	if err == nil || errors.Is(err, errHeadlessLeadStopped) {
		return ""
	}
	if errors.Is(err, errLeadPlanConflict) {
		return leadReasonPlanConflict
	}
	return headlessAuditErrorCode(err)
}

// errLeadPlanConflict 标记「评估轮写计划撞上版本冲突，这一轮的修订被丢弃」。
var errLeadPlanConflict = errors.New("计划修订撞上版本冲突，本轮修订已丢弃")

// leadReasonPlanConflict 是 errLeadPlanConflict 的稳定原因码，只用于留痕：
// 冲突按普通失败计入，走现有的退避与重试上界，不另设计数或时长。
const leadReasonPlanConflict = "plan_conflict"

func leadErrorText(err error) string {
	if err == nil {
		return ""
	}
	text := err.Error()
	if len(text) > 1000 {
		text = text[:1000]
	}
	return text
}

// leadBatchAttempts 汇总某一批节点上已经发生过的领队评估。
//
// 🔴 「问过」和「问成了」不是一回事。只按幂等键判断问没问过，会让**一次失败永久钉死这场行动**：
// 领队那一趟因为网络抖动没跑成，记录照样落下去，下一次推进看到键在就跳过，行动从此不再动，
// 而且没有任何人会发现——它看上去只是「还在跑」。
//
// 所以这里分开数：成功过就不再问（省钱是次要的，重复评估会把同一批报告裁决两次才是主要的），
// 失败过则按退避重来，重来到上界还不成就把人叫进来。
//
// 🔴 失败计数要能被用户的答复清零。到上界后我们问「再试一次 / 结束这个行动」——
// 答了「再试一次」却还按老计数拒绝，那句问话就是假的：行动从此不再问领队、
// 不再问用户、不再产生任何提醒，还继续占着并发预留。
// 所以：**在最后一次答复之后发生的失败才算数**。
// leadBatchState 是「这一批要不要再问领队、怎么问」的全部依据。

// leadReasonTargetUnavailable 是「目标机此刻够不着」的原因码（与 headlessAuditErrorCode 同名）。

// leadEffortFor 给这一次领队调用要用的思考深度。
func leadEffortFor(configured string, shallower bool) string {
	if !shallower {
		return configured
	}
	return leadEffortDowngrade(configured)
}

// leadEffortDowngrade 把思考深度降一档。空值（按目标机默认跑）降成 low：
// 用户明确说了「想浅一点」，那就得真的更浅，不能原样再跑一遍默认档。
func leadEffortDowngrade(effort string) string {
	switch strings.ToLower(strings.TrimSpace(effort)) {
	case "xhigh", "max", "highest", "ultra":
		return "high"
	case "high":
		return "medium"
	default:
		return "low"
	}
}

// recordLeadInvocation 落一次领队调用的痕迹。
//
// 🔴 **不能用推进那条 ctx**：一次推进有整体超时，而领队连着给不出合法形状时，
// 三趟重试的总耗时可能正好把它耗完。那时 ctx 已经过期，这条失败记录写不进去——
// 于是「失败」等价于「没发生过」：退避不生效、上界永远累计不到，
// 一个总是给不出合法结果的领队会被每 20 秒重新起一轮，无限烧订阅额度，
// 而用户既看不到调用记录也收不到任何提醒。
//
// 记账用一条不随推进取消的独立 ctx。
func (a *App) recordLeadInvocation(ctx context.Context, invocation LeadInvocation) {
	recordCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	invocation.FinishedAt = time.Now().UTC()
	invocation.RawResult = truncateRunes(invocation.RawResult, maxLeadInvocationRawRunes)
	if _, err := a.actionRuntime.CompleteLeadInvocation(recordCtx, invocation); err == nil {
		return
	} else if !errors.Is(err, errActionRuntimeNotFound) {
		a.log.Warn("relay: 领队调用记录写入失败")
		return
	}
	// 兼容尚未走 start 的旧调用，以及滚动升级期间旧实例发起、由新实例收尾的记录。
	if _, _, err := a.actionRuntime.AppendLeadInvocation(recordCtx, invocation); err != nil {
		a.log.Warn("relay: 领队调用记录写入失败")
	}
}

// leadInvocationBudget 返回一整次逻辑调用的最坏预算。一次逻辑调用里可能因结果形状不合法
// 重启目标进程；deadline 必须覆盖这些合法重试，否则 watchdog 会把仍在运行的调用判死。
func leadInvocationBudget(call headlessLeadCall) time.Duration {
	timeout := call.Timeout
	if timeout <= 0 {
		timeout = leadTimeoutForEffort(call.Effort)
	}
	attempts := call.MaxAttempts
	if attempts <= 0 || attempts > maxHeadlessLeadAttempts {
		attempts = maxHeadlessLeadAttempts
	}
	return timeout * time.Duration(attempts)
}

// startLeadInvocation 先把 running 事实写稳，再允许产生远程副作用。created=false 表示同一幂等键
// 已经在跑或已经结算；两种情况都不能再起第二趟。
func (a *App) startLeadInvocation(ctx context.Context, invocation LeadInvocation, budget time.Duration) bool {
	if a.actionRuntime == nil {
		return false
	}
	if budget <= 0 {
		budget = headlessLeadTimeout
	}
	now := time.Now().UTC()
	invocation.Outcome = LeadInvocationOutcomeRunning
	invocation.CreatedAt = now
	invocation.Deadline = now.Add(budget)
	recordCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	_, created, err := a.actionRuntime.AppendLeadInvocation(recordCtx, invocation)
	if err != nil {
		a.log.Warn("relay: 领队调用开始记录写入失败")
		return false
	}
	return created
}

// maxActionFieldNotesRunes 是速记的上界。
//
// 它要能装下「机群 + 路径 + 基线 + 已读文档 + 几条结论」，又不能变成第二份提示词——
// 领队每轮都要读它，写得越长省下的时间越少，到某个点就得不偿失。

// recordActionFinalAnswer 把领队交回的终局结论落到行动上。
//
// 幂等且不覆盖已有的那一句：一场行动只有一个结局，后面几轮的空值不该把它抹掉。
func (a *App) recordActionFinalAnswer(ctx context.Context, owner, projectID, answer string) {
	answer = strings.TrimSpace(answer)
	if a.actionRuntime == nil || answer == "" {
		return
	}
	current, found, err := a.actionRuntime.GetProject(ctx, owner, projectID)
	if err != nil || !found || current.FinalAnswer == answer {
		return
	}
	current.FinalAnswer = answer
	if _, updateErr := a.actionRuntime.UpdateProject(ctx, current); updateErr != nil &&
		!errors.Is(updateErr, errActionRuntimeConflict) {
		a.log.Warn("relay: 行动终局结论没能落库",
			zap.String("project", projectID), zap.Error(updateErr))
	}
}

// actionLeadOwnHandFailurePrefix 标记「这条派发失败发生在领队亲自做那一次」。

// maxAwaitingApprovalScan 是上面那次查询的窗口。一场行动同时挂着的授权请求本就极少
// （一个阻塞点在被回答之前不会发第二条），这个数留足余量。

// actionUserMessageReadBy 记在被领队读过的插话上。
//
// 它不是「答复」也不是某个会话结清的待办：这句话已经被带进一次评估了，界面据此把
// 「领队下一次评估时会读到」翻成「已交给领队」。
const actionUserMessageReadBy = "lead-evaluation"

// pendingActionUserMessages 取还没被领队读过的插话。
//
// 🔴 「说出去的话能看到被带进领队的下一次评估」是判据 C6 的后半句。做到它要三件事一起成立：
// 这些消息进提示词、它们参与评估的去重锚（否则一句新话撞上一个「已经评估过」的锚，
// 就永远等不到下一次评估）、评估成功之后被结清（否则每一轮都重讲一遍，越攒越长）。
func (a *App) pendingActionUserMessages(
	ctx context.Context,
	owner string,
	project ActionProject,
) []DecisionInboxEvent {
	// 🔴 按类型查，不要「取最旧 N 条再筛」：收件箱里有好几类事件从来没有人结清，
	// 跑久了的行动前 N 条全是它们，而用户刚说的那句话 seq 最大，正好落在窗口之外。
	// 上限取 maxInboxAckBatch：读回来的这一批稍后要一次性结清，读多了反而清不掉。
	events, err := a.actionRuntime.ListDecisionInboxByType(
		ctx, owner, project.ID, InboxUserMessage, false, maxInboxAckBatch,
	)
	if err != nil {
		return nil
	}
	out := make([]DecisionInboxEvent, 0, len(events))
	for _, event := range events {
		if strings.TrimSpace(event.Payload.Text) != "" {
			out = append(out, event)
		}
	}
	return out
}

// maxStandingUserMessages 是「一直有效的交代」最多带几条。
//
// 取最近的若干条：一场行动里用户不会说几十句，而真说了很多的那种场合，
// 最近说的那些才是当前口径。
const maxStandingUserMessages = 20

// standingActionUserMessages 取这场行动里用户说过的**全部**话（含已被领队读过的）。
//
// 「读过了」不等于「不作数了」。
//
// pendingActionUserMessages 只给还没读的那几条，读完就结清——于是用户定下的**约束**
// 只在它被说出来的那一轮有效，下一轮领队又从零开始。
// 2026-08-28 生产实拍：用户第二轮明确要求「必须连生产才能做的部分不要放进执行节点」，
// 第 2 版照做（6 个节点一个 production 都没有）；第 3 版**又加回来**，还新增了 destructive，
// 于是第一步就被硬拒、整条依赖链一个都动不了。
//
// 结清仍然照旧（它决定的是「这句话有没有被带进过一次评估」，界面据它显示「已交给领队」）；
// 这里另开一份**只读**的视图，把说过的话作为长期口径一并交上去。
func (a *App) standingActionUserMessages(
	ctx context.Context,
	owner string,
	project ActionProject,
) []DecisionInboxEvent {
	if a.actionRuntime == nil {
		return nil
	}
	// 🔴 收件箱是按 seq **升序**返回的（`ORDER BY seq LIMIT ?`）：窗口取小了，
	// 拿到的是最旧的那一批，再取尾巴还是旧的。这里给足窗口，让尾巴真的是最近说的话。
	// 一场行动的插话不会有上千条（未读那一路的上限本身才 128），这个数留足了余量。
	events, err := a.actionRuntime.ListDecisionInboxByType(
		ctx, owner, project.ID, InboxUserMessage, true, 1000,
	)
	if err != nil {
		return nil
	}
	out := make([]DecisionInboxEvent, 0, len(events))
	for _, event := range events {
		// 撤回的那些不算数：用户已经明说不要它了（见 actionUserMessageWithdrawnBy）。
		if event.AckedBySessionID == actionUserMessageWithdrawnBy {
			continue
		}
		if strings.TrimSpace(event.Payload.Text) == "" {
			continue
		}
		out = append(out, event)
	}
	if len(out) > maxStandingUserMessages {
		out = out[len(out)-maxStandingUserMessages:]
	}
	return out
}

// markActionUserMessagesRead 结清这一轮已经带给领队的插话。
func (a *App) markActionUserMessagesRead(
	ctx context.Context,
	owner string,
	project ActionProject,
	messages []DecisionInboxEvent,
) {
	if len(messages) == 0 {
		return
	}
	seqs := make([]uint64, 0, len(messages))
	for _, event := range messages {
		seqs = append(seqs, event.Seq)
	}
	// 一次最多结清 maxInboxAckBatch 条：整批递进去会被判无效，于是一条都清不掉，
	// 那些插话会在之后每一轮里重讲一遍，提示词只增不减。
	for start := 0; start < len(seqs); start += maxInboxAckBatch {
		end := start + maxInboxAckBatch
		if end > len(seqs) {
			end = len(seqs)
		}
		if _, err := a.actionRuntime.AckDecisionInbox(
			ctx, owner, project.ID, actionUserMessageReadBy, seqs[start:end], "", time.Now().UTC(),
		); err != nil {
			// 没结清不影响这一轮已经生效的评估，只是下一轮会再讲一遍。如实记一笔，不重试。
			a.log.Warn("relay: 结清已带给领队的用户插话失败")
			return
		}
	}
}

// maxHarnessWorkspaceEntries 是工作目录清单最多列几个项目。
//
// 与可换模型那份清单同一条纪律：这段话每一轮都要进领队的提示词，列到二十个已经足够
// 覆盖一个人手上真正在动的仓库；再多只会让它为不相干的项目付上下文。
const maxHarnessWorkspaceEntries = 20

// maxHarnessWorkspaceMachines 是每个项目最多列几台机器上的路径。
const maxHarnessWorkspaceMachines = 4

// harnessListableWhenBusy 回答「这个目标此刻不可派，但值不值得列给领队」。
//
// 🔴 判据不是「会不会恢复」，是**领队知道了有没有用**：
//
//	名额满、冷却中、用量到阈值、目录被占、不在时段内 → 说得清、会好、领队据此排先后，列；
//	身份没确认、用量读不到、刚掉线                     → 说不清，列出来只会让它选一个
//	                                                   连状态都不明的目标，不列。
//
// 真的不行的（被策略挡着、没装、交不回结果）本来就不在这条判据里——那些一律不列。
func harnessListableWhenBusy(reason string) bool {
	if dispatchConcurrencyReason(reason) {
		return true
	}
	switch reason {
	case ActionDispatchCooldown, ActionDispatchQuotaThreshold,
		ActionDispatchOutsideSchedule, ActionDispatchWorkspaceBusy:
		return true
	default:
		return false
	}
}

// maxHarnessOptionListEntries 是清单里每一边最多列几个。
//
// 这份清单要进领队的提示词，每一个字都在花上下文；一家真列出几十个模型时，
// 全塞进去只会把「这一步交给谁」淹掉。列不下就如实说还有几个（**不静默截断**）。
const maxHarnessOptionListEntries = 8

// ── 验收（工具面退役后由 harness 承接）────────────────────────────────────────

// pendingActionReview 是一个「已交报告、等裁决」的节点。

// 领队叫不动时那几个固定选项的原文。服务端按原文认，界面按原文查文案
// （查不到就原样显示——执行智能体自己写的选项走的正是这条路）。
const (

	// leadReasonTimeout 与审计原因码同源：这一次是想得比预算久，不是坏了。

	// leadReasonActionSettled：这场行动已经结束，这一轮不会再有结果了。
	// 它不是失败——与用户打断一轮领队同一种语义。
	leadReasonActionSettled = "action_settled"
)

// askActionAboutWorkerReview 把无人值守执行体的一次求助送到用户面前。
//
// 🔴 这条路此前是断的。执行体手上确实有 request_review（提示词专门教它「真需要人的时候
// 有正路」），daemon 也确实把帧发上来了——断在 relay：review.request 只认会话，
// 而无人值守执行体没有会话，于是那一问落在一个没有观众的会话流上，通知被静默挡掉。
//
// 现在它落进**这场行动的收件箱**：界面上看得见、有通知、答得了，
// 答复顺着 payload 里那个 reviewReqId 回到还在阻塞的那次 MCP 调用（见 deliverReviewAnswerFromAction）。
func (a *App) askActionAboutWorkerReview(ev wire.ReviewRequest) {
	if a.actionRuntime == nil {
		return
	}
	call, found := a.headlessLeadReqs.lookup(ev.SessionID)
	if !found || call.Owner == "" || call.ProjectID == "" {
		// 不属于任何一场行动的一次性调用（比如外部委托）：这条路管不着它，
		// 交回既有行为，别在这里替它编一个归属。
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	project, ok, err := a.actionRuntime.GetProject(ctx, call.Owner, call.ProjectID)
	if err != nil || !ok {
		return
	}
	question := strings.TrimSpace(ev.Question)
	if question == "" {
		a.failWorkerReviewImmediately(ev.ReqID, "问题为空")
		return
	}
	// 🔴 问话原文是**执行体自己写的话**，原样带给用户，不经文案表。
	// 那条「relay 只回码不回文案」的红线管的是云鸢自己发的问（questionCode 那一支），
	// 翻译 agent 说的话反而是篡改——同 DecisionInboxPayload.Question 的既有口径。
	// 不带选项的自由提问是合法的：省略要统一成空集合，
	// 不能让 RequestDecision 那道「options 与 optionCodes 至少有一个存在」的校验把它拒掉。
	// 2026-09-05 实际运行验证三次（ap_1fb8335a 执行体④、ap_2b71bcfd 复核 a1/a2）：
	// 执行体问一句开放式问题 → relay 记一行 warn → 收件箱没有卡 → 执行体等满 10 分钟超时。
	options := workerReviewOptions(ev.Options)
	updated, event, created, err := a.actionRuntime.RequestDecision(ctx, ActionDecisionRequest{
		Owner: call.Owner, ProjectID: project.ID,
		WorkOrderID: call.WorkOrderID, Attempt: call.Attempt,
		// 这一次执行的标识必须带上。
		//
		// 工单级问话要求「这条问话来自那一次执行」：RequestDecision 拿它与
		// order.SessionID 比对，两版仓储都一样。而无人值守工单的 SessionID 从
		// markUnattendedWorkerRunning 起就是 `ux_…`，此前这里传空串，`"" != "ux_…"`
		// 恒成立 → errActionRuntimeConflict → 下面那个 return 静默吞掉。
		// 2026-09-04 实际运行验证：四次 request_review 全部零送达，收件箱一行没有，
		// 执行体各等满十分钟超时，而 A8 的回归用例把工单造成「不绑会话」，
		// 两头都是空串、比对恒等，于是那条路从上线起就没通过。
		SessionID:   call.ExecutionID,
		Question:    question,
		Options:     options,
		ReviewReqID: ev.ReqID,
		// 执行体说了它等多久，relay 同源记下截止时刻：过了它，另一端已经没人在等。
		ExpiresAt: workerReviewExpiry(ev.TimeoutMs, time.Now().UTC()),
		// 同一次求助重放（daemon 重连补发）不该问第二遍。
		IdempotencyKey: "worker-review:" + ev.ReqID,
		Now:            time.Now().UTC(),
	})
	if err != nil {
		// 送不进去要说出来。
		//
		// 此前这里与 !created 合成一个静默 return：执行体在那头阻塞到超时，
		// relay 这边一个字都没有，排查时只能从「审计里有 review.request、收件箱里没有」
		// 反推。一条 Warn 的成本极低，而它是这类失效唯一的线索。
		a.log.Warn("relay: 执行体的求助没能进入行动收件箱",
			zap.String("project", project.ID),
			zap.String("workOrder", call.WorkOrderID),
			zap.Uint32("attempt", call.Attempt),
			zap.String("reqId", ev.ReqID), zap.Error(err))
		// 拒收了就当场告诉执行体，别让它对着一张不存在的卡等到超时。
		a.failWorkerReviewImmediately(ev.ReqID, "行动收件箱拒收了这条求助："+err.Error())
		return
	}
	if !created {
		// 幂等命中：同一次求助已经问过了（daemon 重连补发），不重复打扰用户。
		return
	}
	a.notifyActionInbox(event)
	a.emitDecisionAttention(call.Owner, event, attentionEmission{
		accountID: call.Owner,
		kind:      AttentionDecision,
		notifType: notify.TypeActionDecisionRequested,
		eventID:   event.ID,
		// 🔴 带上行动名，否则这条提醒会撞上「说不清哪个会话就不打扰」那道门被静默丢掉——
		// 这里没有会话可给，那正是这条路存在的理由（同 askAboutLeadUnavailable 的注释）。
		actionProjectID: updated.ID,
		actionTitle:     updated.Title,
	})
}

// workerReviewExpiry 把执行体声明的等待时长换算成截止时刻；没声明就没有截止（由工单终态收口）。
func workerReviewExpiry(timeoutMs int64, now time.Time) *time.Time {
	if timeoutMs <= 0 {
		return nil
	}
	at := now.Add(time.Duration(timeoutMs) * time.Millisecond)
	return &at
}

// workerReviewOptions 把执行体省略的选项统一成空集合：自由问答不需要候选项，
// 但 RequestDecision 要求 options 与 optionCodes 至少有一个「存在」。
func workerReviewOptions(options []string) []string {
	if options == nil {
		return []string{}
	}
	return options
}

// cancelSkippedInFlightOrders 把领队点名跳过、而此刻还在跑的工单按「取消这一步」收掉。
func (a *App) cancelSkippedInFlightOrders(ctx context.Context, owner string, project ActionProject, orderIDs []string) {
	for _, id := range orderIDs {
		if _, err := a.cancelActionWorker(ctx, actionCaller{owner: owner, project: project},
			json.RawMessage(`{"work_order_id":`+strconv.Quote(id)+`}`)); err != nil {
			a.log.Warn("relay: 领队跳过了一个在跑的步骤，收工单失败",
				zap.String("project", project.ID), zap.String("workOrder", id), zap.Error(err))
			continue
		}
		a.log.Info("relay: 领队跳过了一个在跑的步骤，已按取消这一步收掉",
			zap.String("project", project.ID), zap.String("workOrder", id))
	}
}

// failWorkerReviewImmediately 把「这条求助没有送到人手上」当场回给还在阻塞的 MCP 调用。
//
// 它走的是答复那条帧（review.response），但带 Error：新 daemon 据此返回工具错误，
// 旧 daemon 只认 Answer——所以 Answer 里放同一句话，且明说「这不是用户的答复」。
func (a *App) failWorkerReviewImmediately(reqID, reason string) {
	pending, found := a.reviews.Peek(reqID)
	if !found {
		return
	}
	if _, ok := a.reviews.Resolve(reqID); !ok {
		return
	}
	text := "［系统］这条求助没有送到用户手上（" + strings.TrimSpace(reason) + "）。" +
		"这不是用户的答复，不代表同意：请按最保守的做法继续，或把「已求助但未送达」如实写进报告。"
	out := wire.ReviewAnswer{ReqID: reqID, SessionID: pending.Req.SessionID, Answer: text, Error: text}
	frame, err := wire.NewFrame(wire.TypeReviewResponse, out)
	if err != nil {
		return
	}
	a.routeToDaemon(pending.MachineID, frame)
	a.streamToWeb(pending.Req.SessionID, wire.TypeReviewResolved, wire.ReviewResolved{
		ReqID: reqID, SessionID: pending.Req.SessionID, Status: wire.ReviewStatusCancelled,
	})
}

// deliverReviewAnswerFromAction 把用户在行动页给的答复送回那次还在阻塞的 MCP 调用。
//
// 🔴 不做这一步，A8 就只修了一半：用户看得见问题、答得了问题，而执行体照样在等——
// 那正是「给了选项却不兑现」，比不给选项更糟。
func (a *App) deliverReviewAnswerFromAction(actor, reqID, answer string) bool {
	pending, found := a.reviews.Peek(reqID)
	if !found {
		// 已经超时撤销或已被别处答走：答复仍然落在收件箱里，领队下一轮读得到。
		// 这里回 true 不是「送到了」，是「不该因此拒收用户这句话」。
		return true
	}
	if !a.ownsMachine(actor, pending.MachineID) {
		a.denyCrossTenant(actor, pending.MachineID, pending.Req.SessionID, "review.response")
		return false
	}
	if _, ok := a.reviews.Resolve(reqID); !ok {
		return true // 并发已被他端答走
	}
	a.audit.Log(AuditEntry{
		Kind: AuditReviewResolve, MachineID: pending.MachineID, SessionID: pending.Req.SessionID,
		Actor: actor, Detail: textx.TruncForAudit(answer),
	})
	out := wire.ReviewAnswer{ReqID: reqID, SessionID: pending.Req.SessionID, Answer: answer}
	frame, err := wire.NewFrame(wire.TypeReviewResponse, out)
	if err != nil {
		return false
	}
	a.routeToDaemon(pending.MachineID, frame)
	a.streamToWeb(pending.Req.SessionID, wire.TypeReviewResolved, wire.ReviewResolved{
		ReqID: reqID, SessionID: pending.Req.SessionID,
		Status: wire.ReviewStatusAnswered, Answer: answer,
	})
	return true
}
