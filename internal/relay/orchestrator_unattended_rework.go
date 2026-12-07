package relay

import (
	"context"
	"strings"
)

// orchestrator_unattended_rework.go —— 无人值守链路上的返工。
//
// 🔴 领队说「这份报告不达标，去返工」，在两条承载上是**两件不同的事**：
//
//   - PTY 承载：执行体会话还活着，返工请求进它的收件箱，它接着干。
//   - 一次性调用：执行体**已经退出了**。返工请求没有接收者——工单停在
//     `changes_requested`，节点状态是「在跑」，于是 harness 既不会派下一批，
//     也不会有人来推这一张。整场行动就此静止，而界面上写着「进行中」。
//
// 这是 收口判据里最后一段死路：前面每一步都跑通了，领队一句「返工」把它钉死。
//
// 修法不新增状态、不改状态机：把用户在界面上点「重试」时走的那条路（RetryWorkOrder →
// queued → 公平队列续派），在无人值守链路上**由 relay 自己按上限走一遍**。

// actionReworkExhaustedReason 是「返工次数用完了，交给人」这一种 needs_review 的理由码。
//
// 🔴 它是**码**，不是文案：relay 只回码、界面按码查话并留兜底（架构红线）。
// 界面据它把通用的「那一步要人看一眼」说得更准一点——为什么要人看，用户有权知道。

// previousAttemptOutput 取这张工单**上一次尝试**交回的报告正文。
//
// 🔴 返工只带理由是不够的：一次性调用的执行体没有记忆，它要「针对性补齐」就得先看见
// 自己上次交了什么。不给，它就自己去找——2026-09-03 生产上那次翻的是用户本机的
// Claude Code 会话记录目录，那里还有他在这个仓库的全部私人会话。
//
// 取不到就返回空串：宁可少一段上下文，也不编一份「上次大概是这么写的」。
func (a *App) previousAttemptOutput(ctx context.Context, owner string, order WorkOrder) string {
	if a.actionRuntime == nil || order.ID == "" || order.Attempt == 0 {
		return ""
	}
	report, found, err := a.actionRuntime.GetLatestWorkReport(ctx, owner, order.ID, order.Attempt)
	if err != nil || !found {
		return ""
	}
	return strings.TrimSpace(report.Summary)
}

// changeRequestFeedback 取这张工单最近一次被要求返工的理由，交给下一次尝试。
//
// 🔴 不带理由的重试是**白跑**：一次性调用的执行体没有记忆，也读不到收件箱——
// 它会照着同一份任务书再做一遍，交回同一份报告，然后被同一个理由再打回来，
// 直到撞上尝试上限。两次真实调用的订阅额度就这么烧掉，而什么都没有变。
//
// 取不到理由时返回空串：那时任务书一字不加，宁可少一段上下文，也不编一句「领队大概是嫌…」。
// previousAttemptTimeout 回答「这一步上一次是不是跑满预算被收割的」，以及它被收割前最后说的话
// 事实来自回执，不来自报告：没收成报告的那一次，报告里什么都没有。
//
// 「上一次」有两种形状：同一张工单的上一次尝试（人点重试、或返工重排），以及**同一步上一张
// 工单**的最后一次尝试——领队把失败的步骤 redo 时，云鸢会为它新开一张工单，新工单自己没有
// 历史，但那一步的历史是真的：不带上，它就会从头再来、再撞一次预算。
func (a *App) previousAttemptTimeout(
	ctx context.Context,
	owner string,
	order WorkOrder,
) (bool, string) {
	if a.actionRuntime == nil || order.ID == "" {
		return false, ""
	}
	receipts, err := a.actionRuntime.ListActionAttemptReceipts(ctx, owner, order.ProjectID, 500)
	if err != nil {
		return false, ""
	}
	if order.Attempt > 0 {
		return receiptTimedOut(receipts, order.ID, order.Attempt)
	}
	if strings.TrimSpace(order.PlanNodeID) == "" {
		return false, ""
	}
	orders, err := a.actionRuntime.ListWorkOrders(ctx, owner, order.ProjectID, 500)
	if err != nil {
		return false, ""
	}
	var previous WorkOrder
	for _, candidate := range orders {
		if candidate.ID == order.ID || candidate.PlanNodeID != order.PlanNodeID ||
			candidate.Attempt == 0 {
			continue
		}
		if previous.ID == "" || candidate.CreatedAt.After(previous.CreatedAt) {
			previous = candidate
		}
	}
	if previous.ID == "" {
		return false, ""
	}
	return receiptTimedOut(receipts, previous.ID, previous.Attempt)
}

func receiptTimedOut(receipts []ActionAttemptReceipt, workOrderID string, attempt uint32) (bool, string) {
	for _, receipt := range receipts {
		if receipt.WorkOrderID != workOrderID || receipt.Attempt != attempt {
			continue
		}
		if receipt.Result != ActionAttemptTimedOut {
			return false, ""
		}
		return true, strings.TrimSpace(receipt.SalvagedOutput)
	}
	return false, ""
}

func (a *App) changeRequestFeedback(
	ctx context.Context,
	owner, projectID, workOrderID string,
) string {
	if a.actionRuntime == nil || workOrderID == "" {
		return ""
	}
	events, err := a.actionRuntime.ListDecisionInboxByType(
		ctx, owner, projectID, InboxChangesRequested, true, 200,
	)
	if err != nil {
		return ""
	}
	// 倒着找：同一张工单可能被打回多次，要的是**最近**那一次。
	for i := len(events) - 1; i >= 0; i-- {
		if events[i].WorkOrderID != workOrderID {
			continue
		}
		if reason := strings.TrimSpace(events[i].Payload.Reason); reason != "" {
			return reason
		}
	}
	return ""
}
