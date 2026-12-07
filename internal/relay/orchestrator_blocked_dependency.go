package relay

import (
	"context"
	"time"

	"go.uber.org/zap"
)

// retryFailedPlanSteps 把失败的步骤重新排上：有工单的重排那张工单（与网页上的「重试」同一条
// 仓储路径），没有工单的把节点放回待办。返回排上的步骤数。
func (a *App) retryFailedPlanSteps(
	ctx context.Context,
	owner string,
	project ActionProject,
) int {
	if a.actionRuntime == nil {
		return 0
	}
	_, nodes, found, err := a.actionRuntime.GetActionPlan(ctx, owner, project.ID, 0)
	if err != nil || !found {
		return 0
	}
	now := time.Now().UTC()
	retried, requeued := 0, 0
	for _, node := range nodes {
		if node.State != ActionPlanNodeFailed {
			continue
		}
		if node.WorkOrderID == "" {
			if a.resetPlanNodeToPending(ctx, owner, project, node, now) {
				retried++
			}
			continue
		}
		order, found, err := a.actionRuntime.GetWorkOrder(ctx, owner, node.WorkOrderID)
		if err != nil || !found {
			continue
		}
		if order.State != WorkOrderFailed {
			// 工单已不在失败态（例如已被收掉）：这一步放回待办，让派发重新建单。
			if a.resetPlanNodeToPending(ctx, owner, project, node, now) {
				retried++
			}
			continue
		}
		if int(order.Attempt) >= maxManualWorkOrderRetryAttempts {
			a.log.Info("relay: 这一步的重试次数已用尽，用户要求的重试没有排上",
				zap.String("project", project.ID), zap.String("node", node.ID),
				zap.String("workOrder", order.ID), zap.Uint32("attempt", order.Attempt))
			continue
		}
		order = a.syncWorkOrderRunOptionsFromPlan(ctx, owner, order)
		if _, err := a.actionRuntime.RetryWorkOrder(
			ctx, owner, order.ID, order.Revision, now, true,
		); err != nil {
			a.log.Warn("relay: 用户要求重试那一步，重排工单失败",
				zap.String("project", project.ID), zap.String("workOrder", order.ID), zap.Error(err))
			continue
		}
		a.dispatchFailureNotes.Delete(project.ID + "\x00" + node.ID)
		retried++
		requeued++
	}
	if requeued > 0 {
		// 重排回队列的工单靠公平队列续派；不等定时扫描，现在就去试一次。
		a.kickQueuedActionWorkers(context.WithoutCancel(ctx), owner)
	}
	return retried
}

func (a *App) resetPlanNodeToPending(
	ctx context.Context,
	owner string,
	project ActionProject,
	node ActionPlanNode,
	now time.Time,
) bool {
	if _, err := a.actionRuntime.ResetActionPlanNode(ctx, owner, project.ID, node.ID, now); err != nil {
		a.log.Warn("relay: 用户要求重试那一步，节点放回待办失败",
			zap.String("project", project.ID), zap.String("node", node.ID), zap.Error(err))
		return false
	}
	a.dispatchFailureNotes.Delete(project.ID + "\x00" + node.ID)
	return true
}

// actionWorkerRetryAckedBy 是结清旧失败信号时记下的「谁结清的」：新的一次尝试。
const actionWorkerRetryAckedBy = "worker-retry"

// ackStaleWorkerFailures 在这张工单新的一次尝试跑起来时，把它此前各次尝试留下的失败信号结清。
//
// 2026-09-05 生产实拍：第 ② 步返工后已经交回、领队也验收了，步骤行上却
// 还挂着上一次「用满了时间上限被中止」的红字。那条信号属于第 1 次尝试，工单已经是第 2 次；
// 界面按工单号取失败原因，取到的永远是那条旧的。
func (a *App) ackStaleWorkerFailures(ctx context.Context, owner string, order WorkOrder) {
	if a.actionRuntime == nil || order.ID == "" || order.Attempt <= 1 {
		return
	}
	events, err := a.actionRuntime.ListDecisionInboxByType(
		ctx, owner, order.ProjectID, InboxWorkerFailed, false, maxInboxAckBatch,
	)
	if err != nil {
		return
	}
	seqs := make([]uint64, 0, 4)
	for _, event := range events {
		if event.WorkOrderID == order.ID && event.Attempt < order.Attempt && event.AckedAt == nil {
			seqs = append(seqs, event.Seq)
		}
	}
	if len(seqs) == 0 {
		return
	}
	if _, err := a.actionRuntime.AckDecisionInbox(
		ctx, owner, order.ProjectID, actionWorkerRetryAckedBy, seqs, "", time.Now().UTC(),
	); err != nil {
		a.log.Warn("relay: 新的一次尝试跑起来了，旧的失败信号没能结清",
			zap.String("workOrder", order.ID), zap.Uint32("attempt", order.Attempt), zap.Error(err))
	}
}
