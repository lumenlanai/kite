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
)

// retireSupersededWorkOrder 把一张「已经被打回、而节点已经重排」的旧工单收干净。
//
// 🔴 redo 会把节点退回待办并清掉 WorkOrderID（carryActionPlanNodeState），
// 于是那张 changes_requested 的旧工单再也没有人指向它。留着它不会卡住计划，
// 但租约巡检会把它标成 needs_review 并推一条提醒给用户——一条谁都看不懂的提醒。
//
// 只收「执行体确实已经结束」的那几种状态。running 不动：那可能真有进程在跑，
// 判断它死没死是租约巡检的事，不是这里的。
// retireOpenWorkOrdersOfSettledProject 把一场**已经落终态**的行动名下还没收的工单一并收掉。
//
// 落终态、还名额、发通知——这三件事都做了，唯独没人管工单。
//
// 2026-09-02 查生产库：全库唯一一条 `queued` 工单 `wo_del_ext_5789be45…` 建于 08-18 02:40，
// 而它的行动 02:53 就已 `cancelled`——那张单在队列里躺了 15 天，并且出现在**每一场新行动**的
// queuePositions 投影里占着位置 1，用户和 MCP 读到的排队信息因此是假的。
// C7 的 watchdog 也只做了一半：它把挂了 14 天的 ap_del_ext_f4d4ee20 判 failed、
// 归还了名额，那张 needs_review 的单至今还在。
//
// 为什么没有别人会收：dispatchQueuedActionWorkers 先看 resource_plan 是否为空（为空才作废），
// 非空就走到下一步查行动状态，`project.State != ActionProjectRunning` 直接 continue——
// **行动已终态的工单在那条路上既不会被派也不会被作废，只会被无限跳过**。
// retireRunningLeadInvocationsOfSettledProject 把一场**已经落终态**的行动名下还挂着的
// 领队调用记录收口。
//
// 🔴 2026-09-03 生产实撞：我取消了行动 A 之后，它的 lead#8 在库里仍是 `outcome=running`——
// 本机那个 opencode 进程早就不在了。取消把状态、名额、工单都收了，唯独没人管这条记录：
// 于是「这场行动有一次调用还在跑」这个假事实会一直挂着，界面据它继续显示
// 「领队正在安排下一步」，排查者也会被它带偏。
//
// 收成 skipped 而不是 failed：那一轮不是失败，是**没有结果了**——这场行动已经结束
// （与用户打断一轮领队时同一种语义，见 leadOutcomeOf）。
func (a *App) retireRunningLeadInvocationsOfSettledProject(
	ctx context.Context,
	owner, projectID string,
) {
	if a.actionRuntime == nil || strings.TrimSpace(projectID) == "" {
		return
	}
	rows, err := a.actionRuntime.ListLeadInvocations(ctx, owner, projectID, 500)
	if err != nil {
		return
	}
	now := time.Now().UTC()
	for _, invocation := range rows {
		if invocation.Outcome != LeadInvocationOutcomeRunning {
			continue
		}
		invocation.Outcome = LeadInvocationOutcomeSkipped
		invocation.ReasonCode = leadReasonActionSettled
		// Attempts 写 1 是**补一个事实**，不是抹掉一个：在途记录按契约恒为 0
		// （normalizeLeadInvocation：outcome=running 时 Attempts 必须为 0，
		// 真实趟数要到收口那一刻才记上），而这一趟确确实实起过。
		invocation.Attempts = 1
		invocation.DurationMs = now.Sub(invocation.CreatedAt).Milliseconds()
		invocation.FinishedAt = now
		if _, completeErr := a.actionRuntime.CompleteLeadInvocation(ctx, invocation); completeErr != nil &&
			!errors.Is(completeErr, errActionRuntimeNotFound) {
			a.log.Warn("relay: 行动已结束，在途领队调用收口失败",
				zap.String("project", projectID), zap.Error(completeErr))
		}
	}
}

func (a *App) retireOpenWorkOrdersOfSettledProject(ctx context.Context, owner, projectID string) {
	a.retireRunningLeadInvocationsOfSettledProject(ctx, owner, projectID)
	if a.actionRuntime == nil || strings.TrimSpace(projectID) == "" {
		return
	}
	orders, err := a.actionRuntime.ListWorkOrders(ctx, owner, projectID, 1000)
	if err != nil {
		a.log.Warn("relay: 行动已终态，读它的工单失败",
			zap.String("project", projectID), zap.Error(err))
		return
	}
	for _, order := range orders {
		switch order.State {
		case WorkOrderQueued, WorkOrderChangesRequested, WorkOrderNeedsReview, WorkOrderBlocked:
		default:
			// running 不动：那可能真有进程在跑，判它死没死是租约巡检的事。
			continue
		}
		order.State = WorkOrderCancelled
		order.CancelReason = WorkOrderCancelProject
		if _, updateErr := a.actionRuntime.UpdateWorkOrder(ctx, order); updateErr != nil &&
			!errors.Is(updateErr, errActionRuntimeConflict) {
			a.log.Warn("relay: 行动已终态，收掉它遗留的工单失败",
				zap.String("project", projectID), zap.String("workOrder", order.ID),
				zap.Error(updateErr))
		}
	}
	// 遗留的**问**同样要收。行动都结束了，云鸢自己发的那些问的前提
	// 一条都不成立了——留着就是一条永远待回复的东西挂在时间线上，点下去也不会有事发生。
	//
	// 这一条是本版自省抓到的： 新加的授权请求（「这一步要你点头」）此前没有任何
	// 一条路会收它。用户在生产上撞到批准不生效之后**结束了那个行动**，那条问就那样留着。
	if superseded, err := a.supersedeSelfAskedQuestions(ctx, owner, projectID); err != nil {
		a.log.Warn("relay: 行动已终态，作废它遗留的提问失败",
			zap.String("project", projectID), zap.Error(err))
	} else if superseded > 0 {
		a.log.Info("relay: 行动已终态，作废它遗留的提问",
			zap.String("project", projectID), zap.Int("superseded", superseded))
		a.pushActionAttention(ctx, owner)
	}
	// [汇流 DC-1] 领队与执行体自己写的问同样没人等了：作废并说清原因，通知一并收掉。
	// 转入终态那一刻钩子已经收过一遍（onActionProjectEnteredTerminal）；这里是对账兜底，
	// 也收掉钩子上线之前就已结束的那些行动遗留的问。
	a.voidOpenQuestionsOfEndedProject(ctx, owner, projectID)
}

func (a *App) retireSupersededWorkOrder(ctx context.Context, owner, orderID string) {
	if a.actionRuntime == nil || strings.TrimSpace(orderID) == "" {
		return
	}
	order, found, err := a.actionRuntime.GetWorkOrder(ctx, owner, orderID)
	if err != nil || !found {
		return
	}
	switch order.State {
	case WorkOrderQueued, WorkOrderChangesRequested, WorkOrderNeedsReview, WorkOrderBlocked:
	case WorkOrderAccepted:
		// 已验收的工单是**历史**，不改写它：验收过的事实留在账上，节点与它解绑
		//（carryActionPlanNodeState 已清掉 WorkOrderID），下一拍 syncActionPlanNodes 不再拿这张
		// 终态旧单把刚重置的节点翻回 done。此前这里直接 return、节点又被翻回去，「已经验收通过的
		// 步骤置 redo」在服务端从来走不通（2026-09-05 实际运行验证两次，ap_1fb8335a r3 / r4）。
		a.log.Info("relay: 领队要求推倒重做，已验收的旧工单保留为历史、节点解绑",
			zap.String("workOrder", orderID), zap.String("node", order.PlanNodeID))
		return
	case WorkOrderReported:
		// 交回了报告还没裁决的：这一版领队既然要推倒重做，那份报告不再有人裁决，收掉。
	case WorkOrderRunning, WorkOrderDispatching:
		// 还在跑的那张：按「取消这一步」的路走——kill 执行体、放认领、工单 cancelled。
		project, found, projectErr := a.actionRuntime.GetProject(ctx, owner, order.ProjectID)
		if projectErr != nil || !found {
			return
		}
		if _, cancelErr := a.cancelActionWorker(ctx, actionCaller{owner: owner, project: project},
			json.RawMessage(`{"work_order_id":`+strconv.Quote(order.ID)+`}`)); cancelErr != nil {
			a.log.Warn("relay: 推倒重做时收掉在跑的旧工单失败",
				zap.String("workOrder", orderID), zap.Error(cancelErr))
		}
		return
	default:
		return
	}
	order.State = WorkOrderCancelled
	order.CancelReason = WorkOrderCancelSuperseded
	if _, err := a.actionRuntime.UpdateWorkOrder(ctx, order); err != nil &&
		!errors.Is(err, errActionRuntimeConflict) {
		a.log.Warn("relay: 打回后收掉旧工单失败",
			zap.String("workOrder", orderID), zap.Error(err))
		return
	}
	a.log.Info("relay: 领队要求推倒重做，旧工单已退役",
		zap.String("workOrder", orderID), zap.String("node", order.PlanNodeID))
}

// redoneWorkOrderIDs 取出这一版里被点名重做的那些步骤**当前挂着的**工单号。
//
// 必须在存新修订之前取：存完之后 redo 的节点已经把 WorkOrderID 清空了，那时查不到它。
func redoneWorkOrderIDs(previous []ActionPlanNode, proposal leadPlanProposal) []string {
	redo := redoNodeIDsFromProposal(proposal)
	if len(redo) == 0 {
		return nil
	}
	out := make([]string, 0, len(redo))
	for _, node := range previous {
		if redo[strings.TrimSpace(node.ID)] && node.WorkOrderID != "" {
			out = append(out, node.WorkOrderID)
		}
	}
	return out
}

// retireWorkOrders 把这些旧工单逐个收干净。只在新一版计划**真的存进去了**之后调用。
func (a *App) retireWorkOrders(ctx context.Context, owner string, orderIDs []string) {
	for _, id := range orderIDs {
		a.retireSupersededWorkOrder(ctx, owner, id)
	}
}

// validateLeadPlanNodeDelegation 拦住「只读的活也派一个执行体」。
//
// 判据是节点自陈的 writesFiles，而不是任务大小——理由写在 leadPlanNodeSpec.WritesFiles 上。
// 只在**显式填了 false** 时才拦：null 是「没说」，不拿一个我们并不知道的事实去拦人。
//
// 🔴 两个例外，都不是「网开一面」，是这条判据本来就不覆盖的情形：
//
//	① 独立审查（independentReview）——它只读，但独立性就是它的目的；
//	② 目标机不是领队自己那台——领队只读得到自己所在机器上的文件，
//	   一件「在另一台机器上核实」的只读活，它自己做不了。
func validateLeadPlanNodeDelegation(
	proposal leadPlanProposal,
	leadMachineID string,
	current []ActionPlanNode,
) error {
	lead := strings.TrimSpace(leadMachineID)
	// 🔴 已经做完、这一版又没点名重做的步骤**不受这条约束**。
	//
	// 它们留在计划里只是为了带上完成状态（carryActionPlanNodeState），不会再被派出去——
	// 拿「不该派执行体」去拒绝一件**已经做完的事**，等于要求领队回头改写历史，
	// 而每一轮评估都会再拒一次：一份本来没问题的计划从此存不进去。
	settled := make(map[string]bool, len(current))
	for _, node := range current {
		if node.State == ActionPlanNodeDone {
			settled[strings.TrimSpace(node.ID)] = true
		}
	}
	for _, spec := range proposal.Nodes {
		if spec.WritesFiles == nil || *spec.WritesFiles || spec.IndependentReview {
			continue
		}
		if settled[strings.TrimSpace(spec.ID)] && !spec.Redo {
			continue
		}
		if lead == "" || !nodeTargetsOnlyMachine(spec, lead) {
			continue
		}
		return fmt.Errorf(
			"%s 这一步你自己写了它不动任何文件，却为它排了一个执行体。"+
				"只读的调研与核实你这一轮就做得了——你有读代码、翻目录、跑只读命令的权限，"+
				"而且你拟这份计划的时候本来就在读同一个仓库。"+
				"把它做掉，结论写进 summary（或 answer），别把这一步留在计划里；"+
				"如果它其实要改文件，就把 writesFiles 改成 true；"+
				"如果它是独立审查，就把 independentReview 置为 true",
			strings.TrimSpace(spec.ID),
		)
	}
	return nil
}

// nodeTargetsOnlyMachine 报告这一步的候选目标是不是**只有**这一台机器。
//
// 只要有一个候选落在别的机器上，就说明这件事未必做得到在领队本机完成——不拦。
func nodeTargetsOnlyMachine(spec leadPlanNodeSpec, machineID string) bool {
	targets := append(append([]ActionPlanTarget{}, spec.RecommendedTargets...), spec.FallbackTargets...)
	if len(targets) == 0 {
		return false
	}
	for _, target := range targets {
		if strings.TrimSpace(target.MachineID) != machineID {
			return false
		}
	}
	return true
}

// actionWorkspaceHolder 是占着一把工作区锁的那一步：它是谁，以及它叫什么名字。
//
// 此前这里只留名字（文案要用），于是**分不出占着它的是不是本节点自己**——
// 而那正是 2026-09-03 生产上那把死锁的成因，见 nodeWorkspaceTaken。
