package relay

import (
	"context"

	"github.com/lumenlanai/kite/wire"
)

func (a *App) botRunIdentityFor(ctx context.Context, owner, originMachine, callID string) (botCaller, error) {
	call, ok := a.headlessLeadReqs.activeCall(callID)
	if !ok || call.Kind != HeadlessKindBot || call.Owner != owner || call.MachineID != originMachine ||
		a.bots == nil || !a.ownsMachine(owner, originMachine) {
		return botCaller{}, errActionSessionIdentity
	}
	run, err := a.bots.getRun(ctx, owner, call.BotRunID)
	if err != nil || run.State != "running" || run.ReqID != callID {
		return botCaller{}, errActionSessionIdentity
	}
	return botCaller{owner: owner, botID: run.BotID, runID: run.RunID}, nil
}

// 无人值守领队与执行体的行动身份（2026-09-06 实际运行验证 J3）。
//
// 🔴 行动类工具此前统一走 actionIdentityFor，它只认会话表里**正在运行的会话**。一次性调用
// （领队 `--profile lead`、执行体 `--profile worker`）没有会话——daemon 给桥的是调用号
// `lead_…`，relay 侧的权威事实在 headless 登记表里。于是自领队改成一次性调用以来，
// get_work_report / get_action_context 这些工具对领队与执行体**从来没通过**：
// 同一个领队、同一次调用里记忆工具通（memoryToolOwnerFor 认了 `lead_` 前缀）、行动工具全断。
// 的回归直接构造 actionIdentity 调函数，绕开了这一段——回归必须从真实入口打进去。
//
// 身份反查的依据与记忆工具那条路同源：调用还在跑、属于这个账号、目标机就是发起工具调用的这台。
// 领队 → orchestrator 身份（没有会话，session 只带调用号与机器）；
// 执行体 → 由登记的工单反查 → worker 身份（session.ID 取工单上的执行标识，
// 交报告 / 求助那些路径拿它与 order.SessionID 比对）。
func (a *App) headlessActionIdentityFor(
	ctx context.Context,
	owner, originMachine, callID string,
) (actionIdentity, error) {
	if a.headlessLeadReqs == nil {
		return actionIdentity{}, errActionSessionIdentity
	}
	call, ok := a.headlessLeadReqs.activeCall(callID)
	if !ok || call.Owner != owner || call.MachineID != originMachine || call.ProjectID == "" {
		return actionIdentity{}, errActionSessionIdentity
	}
	project, found, err := a.actionRuntime.GetProject(ctx, owner, call.ProjectID)
	if err != nil || !found {
		return actionIdentity{}, errActionSessionIdentity
	}
	switch scopeOfHeadlessCall(call).kind {
	case HeadlessKindLead:
		return actionIdentity{
			owner: owner, project: project,
			session: Session{
				ID: callID, MachineID: originMachine, Agent: call.Agent, Running: true,
				ActionRole: wire.ActionRoleOrchestrator, ActionProjectID: project.ID,
			},
			role: wire.ActionRoleOrchestrator,
		}, nil
	case HeadlessKindWorker:
		if call.WorkOrderID == "" {
			return actionIdentity{}, errActionSessionIdentity
		}
		order, found, err := a.actionRuntime.GetWorkOrder(ctx, owner, call.WorkOrderID)
		if err != nil || !found || order.ProjectID != project.ID ||
			order.TargetMachine != originMachine ||
			(call.Attempt != 0 && order.Attempt != call.Attempt) {
			return actionIdentity{}, errActionSessionIdentity
		}
		switch order.State {
		case WorkOrderRunning, WorkOrderReported, WorkOrderChangesRequested,
			WorkOrderNeedsReview, WorkOrderBlocked:
		default:
			return actionIdentity{}, errActionSessionIdentity
		}
		return actionIdentity{
			owner: owner, project: project, order: order,
			session: Session{
				ID: order.SessionID, MachineID: originMachine, Agent: order.TargetAgent, Running: true,
				ActionRole: wire.ActionRoleWorker, ActionProjectID: project.ID,
				ActionWorkOrderID: order.ID, ActionAttempt: order.Attempt,
			},
			role: wire.ActionRoleWorker,
		}, nil
	default:
		return actionIdentity{}, errActionSessionIdentity
	}
}
