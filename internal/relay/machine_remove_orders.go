package relay

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"go.uber.org/zap"
)

// workOrderMachineRemoved 是工单因目标电脑被移除而失败时写进收件箱的原因码。
// 文案归网页按码查；relay 只回码。
const workOrderMachineRemoved = "machine_removed"

// machineOrderSettlement 汇总一次移除里工单被收掉的情况，进审计 Detail。
type machineOrderSettlement struct {
	Failed    int
	Cancelled int
	// projects 记下被动到的行动，提交后逐个唤起领队重新安排。
	projects map[string]struct{}
}

func (s machineOrderSettlement) detail() string {
	return fmt.Sprintf(" orders_failed=%d orders_cancelled=%d", s.Failed, s.Cancelled)
}

// settleOrdersOfRemovedMachine 把以这台电脑为目标、还没结束的工单收掉。
//
// 目标电脑没了，这些工单永远不会再有人接：不收，行动里就多出一批永远「在跑 / 在等」的僵尸，
// 领队也不会被唤起重新安排。收法按状态机允许的出路走：
//   - queued 只能作废：带 discard，节点放回待办，下一轮重新决议目标；
//   - reported / changes_requested 先转 needs_review，再失败（状态机没有直达 failed 的出口）；
//   - dispatching / running / needs_review / blocked 直接失败。
//
// 失败的原因先写进收件箱（worker_failed + machine_removed），再落终态：信号校验要求工单
// 仍未结算。没有会话号或没有执行次数的（还没真正跑起来），收件箱收不下，只落终态。
// 这一步幂等：重试时已结束的工单读出来就跳过。
func (a *App) settleOrdersOfRemovedMachine(ctx context.Context, owner, machineID string) (machineOrderSettlement, error) {
	out := machineOrderSettlement{projects: map[string]struct{}{}}
	db := a.machineIdentityDB()
	if a.actionRuntime == nil || db == nil {
		return out, nil
	}
	rows, err := db.QueryContext(ctx,
		`SELECT id FROM work_orders WHERE owner=? AND target_machine=? AND state NOT IN (?,?,?)`,
		owner, machineID, WorkOrderAccepted, WorkOrderFailed, WorkOrderCancelled)
	if err != nil {
		return out, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			_ = rows.Close()
			return out, err
		}
		ids = append(ids, id)
	}
	if err = rows.Err(); err != nil {
		_ = rows.Close()
		return out, err
	}
	_ = rows.Close()
	for _, id := range ids {
		order, found, getErr := a.actionRuntime.GetWorkOrder(ctx, owner, id)
		if getErr != nil {
			return out, getErr
		}
		if !found || actionWorkOrderTerminal(order.State) {
			continue
		}
		settled, cancelled, settleErr := a.settleOneOrderOfRemovedMachine(ctx, owner, order)
		if settleErr != nil {
			return out, settleErr
		}
		switch {
		case cancelled:
			out.Cancelled++
		case settled:
			out.Failed++
		default:
			continue
		}
		out.projects[order.ProjectID] = struct{}{}
	}
	return out, nil
}

func (a *App) settleOneOrderOfRemovedMachine(ctx context.Context, owner string, order WorkOrder) (failed, cancelled bool, err error) {
	if order.State == WorkOrderQueued {
		order.State = WorkOrderCancelled
		order.CancelReason = WorkOrderCancelDiscard
		if _, err = a.actionRuntime.UpdateWorkOrder(ctx, order); err != nil {
			return false, false, a.orderSettleError(order, err)
		}
		return false, true, nil
	}
	// 失败原因先于终态写进收件箱：信号只收还没结算的工单。
	if order.SessionID != "" && order.Attempt > 0 {
		event, created, sigErr := a.actionRuntime.AppendWorkerSignal(ctx, WorkerSignal{
			Owner: owner, ProjectID: order.ProjectID, WorkOrderID: order.ID,
			Attempt: order.Attempt, SessionID: order.SessionID,
			Type: InboxWorkerFailed, Reason: workOrderMachineRemoved,
			IdempotencyKey: "machine-removed:" + order.ID + ":" + strconv.FormatUint(uint64(order.Attempt), 10),
			Now:            time.Now().UTC(),
		})
		if sigErr != nil {
			return false, false, a.orderSettleError(order, sigErr)
		}
		if created {
			a.notifyActionInbox(event)
		}
	}
	if order.State == WorkOrderReported || order.State == WorkOrderChangesRequested {
		order.State = WorkOrderNeedsReview
		updated, updErr := a.actionRuntime.UpdateWorkOrder(ctx, order)
		if updErr != nil {
			return false, false, a.orderSettleError(order, updErr)
		}
		order = updated
	}
	order.State = WorkOrderFailed
	if _, err = a.actionRuntime.UpdateWorkOrder(ctx, order); err != nil {
		return false, false, a.orderSettleError(order, err)
	}
	a.releaseOrderClaims(ctx, owner, order)
	return true, false, nil
}

// orderSettleError 记一行日志并让移除整体失败：工单没收掉就不能删电脑，重试时已结束的会被跳过。
// 工单被别的路径抢先改动（修订号冲突）也走这里，重试读到新状态即可。
func (a *App) orderSettleError(order WorkOrder, err error) error {
	a.log.Warn("machine removal: work order settlement failed",
		zap.String("workOrder", order.ID), zap.String("state", order.State), zap.Error(err))
	return errMachineUnavailable
}

// releaseOrderClaims 释放这张工单这一次执行占着的资源名额；租约本来也会到期，释放只是不让名额白占。
func (a *App) releaseOrderClaims(ctx context.Context, owner string, order WorkOrder) {
	claims, err := a.actionRuntime.ListClaims(ctx, owner, 5000)
	if err != nil {
		return
	}
	for _, claim := range claims {
		if claim.WorkOrderID == order.ID && claim.Attempt == order.Attempt {
			_, _ = a.actionRuntime.ReleaseClaim(ctx, owner, claim.ID, claim.Attempt, claim.LeaseOwner)
		}
	}
}

// kickProjectsOfSettledOrders 让领队重新安排被动到的行动。提交成功之后才调：移除没落下就不该打扰领队。
func (a *App) kickProjectsOfSettledOrders(owner string, settled machineOrderSettlement) {
	if a.actionRuntime == nil {
		return
	}
	for projectID := range settled.projects {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		project, found, err := a.actionRuntime.GetProject(ctx, owner, projectID)
		cancel()
		if err != nil || !found || project.State != ActionProjectRunning {
			continue
		}

	}
}
