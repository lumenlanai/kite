package relay

import (
	"context"
	"strings"
	"time"

	"github.com/lumenlanai/kite/ext"
)

// ensureEffectiveActionEvaluationScope 仍重验领队自身的账号、排班、在线、安装、名额与工作区硬门，
// 但不要求此刻另有一个空闲 worker。等待验收的工单在领队裁决前本来就占着 worker 名额；
// 若评估也要求空闲名额，会形成「先验收才释放、先释放才允许验收」的闭环死锁。
func (a *App) ensureEffectiveActionEvaluationScope(
	ctx context.Context,
	owner string,
	project ActionProject,
) bool {
	return a.ensureEffectiveActionLeadScopeFor(ctx, owner, project, false)
}

func (a *App) ensureEffectiveActionLeadScopeFor(
	ctx context.Context,
	owner string,
	project ActionProject,
	requireWorker bool,
) bool {
	code := a.effectiveActionLeadWaitCode(ctx, owner, project, requireWorker)
	if code != "" {
		a.recordActionResourceWait(ctx, owner, project, code)
		return false
	}
	if project.State == ActionProjectWaitingResource || !project.ResourceWaitSince.IsZero() {
		if current, found, err := a.actionRuntime.GetProject(ctx, owner, project.ID); err == nil && found {
			_, _ = a.leaveActionResourceWait(ctx, current)
		}
	}
	return true
}

func (a *App) effectiveActionLeadWaitCode(
	ctx context.Context,
	owner string,
	project ActionProject,
	requireWorker bool,
) string {
	lead := project.OrchestratorSnapshot
	if lead.MachineID == "" || lead.Agent == "" {
		return "dispatch_" + ActionDispatchScopeNotGranted
	}
	scope, active, scopeErr := a.effectiveScope(owner, lead.MachineID)
	if scopeErr != nil || !active || !scope.AllowsAgent(lead.Agent) ||
		!scope.AllowsWorkspace(lead.Workspace) {
		return "dispatch_" + ActionDispatchScopeNotGranted
	}

	target := ActionResourceTargetSnapshot{
		MachineID:              lead.MachineID,
		Agent:                  lead.Agent,
		Online:                 false,
		Installed:              false,
		QuotaStatus:            ActionQuotaUnavailable,
		AccountDiscoveryStatus: ActionAccountUnavailable,
		QuotaScopeConfidence:   "low",
	}
	for _, machine := range a.buildFleetSnapshotFor(owner).Machines {
		if machine.ID != lead.MachineID {
			continue
		}
		target.Online = machine.Online
		for _, agent := range machine.Agents {
			if agent.Name != lead.Agent {
				continue
			}
			target.Installed = agent.Installed
			target.Vendor = agent.Vendor
			if target.Vendor == "" {
				target.Vendor = lead.Agent
			}
			break
		}
		break
	}
	if !target.Online {
		return "dispatch_" + ActionDispatchMachineOffline
	}
	if !target.Installed {
		return "dispatch_" + ActionDispatchAgentUnavailable
	}
	// 领队所在的电脑被标成环境机 / 生产机：不能在那里开领队。有自己的原因码——
	// 说成「没有授权」会把用户引去查授权，说成额度更不对。
	if code, _ := a.machinePurposeGate(lead.MachineID); code != "" {
		if code == machinePurposeUnavailable {
			return "dispatch_" + ActionDispatchMachineOffline // 暂时确认不了用途：按暂不可用等一等
		}
		return "dispatch_" + ActionDispatchMachinePurpose
	}
	if allowed, _, _ := a.evaluateAgentSessionStart(owner, lead.MachineID); !allowed {
		_, code, _ := a.gateProvider().Concurrency(ctx, owner, ext.GateDispatchCommit)
		return "dispatch_" + accountCode(code)
	}
	if !a.hub.DaemonSupportsAgentQuota(lead.MachineID) {
		target.QuotaStatus = ActionQuotaUnsupported
		target.AccountDiscoveryStatus = ActionAccountUnsupported
	} else {
		target = a.queryActionQuotaWithRefresh(
			ctx, owner, project.OrchestratorSessionID, target,
			time.Duration(defaultOrchestratorQuotaStaleAfterSeconds)*time.Second,
			time.Duration(defaultOrchestratorQuotaRefreshAfterSeconds)*time.Second,
		)
	}
	if reason := evaluateActionLeadTarget(target, time.Now().UTC()); reason != "" {
		return "dispatch_" + reason
	}
	if !requireWorker {
		return ""
	}

	// 计划只能在至少一个执行体此刻满足同一套硬门时产生。完整快照留在 relay 内部，
	// 只有 effectiveActionScope 会进入提示词和行动上下文工具。
	workerSnapshot, err := a.buildActionResourceSnapshotForDispatch(ctx, owner, project)
	if err != nil {
		return "dispatch_" + ActionDispatchQuotaUnavailable
	}
	if len(effectiveActionScope(workerSnapshot).Targets) == 0 {
		return effectiveActionScopeWaitCode(workerSnapshot)
	}
	return ""
}

func evaluateActionLeadTarget(target ActionResourceTargetSnapshot, now time.Time) string {
	if target.AccountDiscoveryStatus == ActionAccountUnavailable ||
		target.AccountDiscoveryStatus == ActionAccountNotLoggedIn ||
		(target.AccountDiscoveryStatus == ActionAccountDetected && strings.TrimSpace(target.AccountID) == "") {
		return ActionDispatchAccountUnconfirmed
	}
	if reason, _ := evaluateActionQuota(target, OrchestratorQuotaPolicy{}, nil, now); reason != "" {
		return reason
	}
	return ""
}

func effectiveActionScopeWaitCode(snapshot ActionResourceSnapshot) string {
	for _, target := range snapshot.Targets {
		if target.Reason != "" && actionDispatchReasonTransient(target.Reason) {
			return "dispatch_" + target.Reason
		}
	}
	return "dispatch_" + ActionDispatchScopeNotGranted
}
