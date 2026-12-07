package relay

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

var errActionSessionIdentity = errors.New("action session identity rejected")

// actionSessionTaskTitle 只从当前账号的耐久行动图解析标题，不信任 daemon 回流的 action id/role。
// 领队用项目标题；执行子任务用 WorkOrder objective。完整身份不匹配时拒绝取名，避免跨项目信息泄漏。
func (a *App) actionSessionTaskTitle(
	ctx context.Context,
	machineID string,
	ev wire.SessionStarted,
) (string, error) {
	if ev.ActionRole == "" {
		return "", nil
	}
	if a.actionRuntime == nil || ev.ActionProjectID == "" || !ev.TUI || ev.Kind == wire.SessionKindShell {
		return "", errActionSessionIdentity
	}
	owner, owned, err := lookupMachineOwner(a.authn, machineID)
	if err != nil {
		return "", fmt.Errorf("%w: owner lookup: %v", errActionSessionIdentity, err)
	}
	if !owned || owner == "" {
		return "", fmt.Errorf("%w: target machine has no account owner", errActionSessionIdentity)
	}
	project, found, err := a.actionRuntime.GetProject(ctx, owner, ev.ActionProjectID)
	if err != nil {
		return "", fmt.Errorf("%w: project lookup: %v", errActionSessionIdentity, err)
	}
	if !found || project.Owner != owner {
		return "", errActionSessionIdentity
	}

	switch ev.ActionRole {
	case wire.ActionRoleOrchestrator:
		if ev.ActionWorkOrderID != "" || ev.ActionAttempt != 0 ||
			project.OrchestratorSnapshot.MachineID != machineID ||
			project.OrchestratorSnapshot.Agent != ev.Agent ||
			project.OrchestratorSnapshot.Workspace != ev.Workspace ||
			project.OrchestratorSessionID != ev.SessionID {
			return "", errActionSessionIdentity
		}
		return actionDisplayTitle(project.Title), nil
	case wire.ActionRoleWorker:
		if ev.ActionWorkOrderID == "" || ev.ActionAttempt == 0 {
			return "", errActionSessionIdentity
		}
		order, found, err := a.actionRuntime.GetWorkOrder(ctx, owner, ev.ActionWorkOrderID)
		if err != nil {
			return "", fmt.Errorf("%w: work order lookup: %v", errActionSessionIdentity, err)
		}
		expectedWorkspace := order.ResourcePlan.CanonicalWorkspace
		if expectedWorkspace == "" {
			expectedWorkspace = order.Workspace
		}
		if !found || order.ProjectID != project.ID ||
			order.TargetMachine != machineID || order.TargetAgent != ev.Agent ||
			expectedWorkspace != ev.Workspace || order.Attempt != ev.ActionAttempt ||
			order.SessionID != ev.SessionID {
			return "", errActionSessionIdentity
		}
		// 会话名走标题位的收敛口，不是把 objective 原样搬过来。
		// objective 是正文位——调用方按契约往里写完整上下文是对的，把那一整段当会话名才是错的。
		return actionDisplayTitle(order.Objective), nil
	default:
		return "", errActionSessionIdentity
	}
}

func (a *App) setInitialSessionTitle(ctx context.Context, machineID string, ev wire.SessionStarted) {
	if ev.ActionRole != "" {
		title, err := a.actionSessionTaskTitle(ctx, machineID, ev)
		if err != nil {
			a.log.Warn("relay: 行动会话标题身份解析失败，保留空标题等待可靠重放",
				zap.String("machine", machineID), zap.String("session", ev.SessionID),
				zap.String("project", ev.ActionProjectID), zap.String("workOrder", ev.ActionWorkOrderID),
				zap.String("role", string(ev.ActionRole)), zap.Error(err))
			return
		}
		if _, err := a.sessions.SetActionTitle(ev.SessionID, title); err != nil {
			a.reportSessionPersistenceFailure(machineID, ev.SessionID, err)
		}
		return
	}
	if title := defaultSessionTitle(ev.Agent, ev.Vendor, ev.Workspace, ev.Kind); title != "" {
		if _, err := a.sessions.SetTitleIfEmpty(ev.SessionID, title); err != nil {
			a.reportSessionPersistenceFailure(machineID, ev.SessionID, err)
		}
	}
}

// failActionInitialPrompt 收敛“会话已建成但任务没写进去”的半成功：停止空 PTY，领队项目记失败；
// worker 进入既有 needs_review + 释放 claim 路径。重复 session.error 幂等，不会覆盖已终结行动。
func (a *App) failActionInitialPrompt(session Session) {
	if session.ActionRole == "" || a.actionRuntime == nil {
		return
	}
	a.killActionSession(session.MachineID, session.ID)
	if session.ActionRole == wire.ActionRoleWorker {
		a.handleActionSessionEnded(session)
		return
	}
	owner, owned, err := lookupMachineOwner(a.authn, session.MachineID)
	if err != nil || !owned || owner == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	project, found, err := a.actionRuntime.GetProject(ctx, owner, session.ActionProjectID)
	if err != nil || !found || project.OrchestratorSessionID != session.ID || actionProjectTerminal(project.State) {
		return
	}
	project.State = ActionProjectFailed
	if _, err := a.actionRuntime.UpdateProject(ctx, project); err != nil {
		a.log.Warn("relay: 领队首条任务投递失败后收敛项目失败态失败",
			zap.String("project", project.ID), zap.String("session", session.ID), zap.Error(err))
	}
}

// validateActionSessionStarted binds an action identity only after re-reading the durable graph.
// The daemon echo is correlation material, never authorization. A partial binding is rejected;
// an unbound ordinary session remains on the existing lifecycle path.
func (a *App) validateActionSessionStarted(
	ctx context.Context,
	machineID string,
	ev wire.SessionStarted,
) error {
	hasAny := ev.ActionProjectID != "" || ev.ActionWorkOrderID != "" ||
		ev.ActionRole != "" || ev.ActionAttempt != 0
	if !hasAny {
		return nil
	}
	if a.actionRuntime == nil || ev.ActionProjectID == "" || ev.ActionRole == "" ||
		!ev.TUI || ev.Kind == wire.SessionKindShell {
		return errActionSessionIdentity
	}
	owner, owned, err := lookupMachineOwner(a.authn, machineID)
	if err != nil {
		return fmt.Errorf("%w: owner lookup: %v", errActionSessionIdentity, err)
	}
	if !owned || owner == "" {
		return fmt.Errorf("%w: target machine has no account owner", errActionSessionIdentity)
	}
	project, found, err := a.actionRuntime.GetProject(ctx, owner, ev.ActionProjectID)
	if err != nil {
		return fmt.Errorf("%w: project lookup: %v", errActionSessionIdentity, err)
	}
	if !found || project.Owner != owner {
		return errActionSessionIdentity
	}

	switch ev.ActionRole {
	case wire.ActionRoleOrchestrator:
		if ev.ActionWorkOrderID != "" || ev.ActionAttempt != 0 ||
			project.OrchestratorSnapshot.MachineID != machineID ||
			project.OrchestratorSnapshot.Agent != ev.Agent ||
			project.OrchestratorSnapshot.Workspace != ev.Workspace ||
			project.OrchestratorSessionID != ev.SessionID {
			return errActionSessionIdentity
		}
		switch project.State {
		case ActionProjectRunning, ActionProjectWaitingDecision:
			return nil
		case ActionProjectPaused:
			project.State = ActionProjectRunning
			if _, err := a.actionRuntime.UpdateProject(ctx, project); err != nil {
				return fmt.Errorf("%w: resume orchestrator: %v", errActionSessionIdentity, err)
			}
			return nil
		default:
			return errActionSessionIdentity
		}

	case wire.ActionRoleWorker:
		if ev.ActionWorkOrderID == "" || ev.ActionAttempt == 0 {
			return errActionSessionIdentity
		}
		order, found, err := a.actionRuntime.GetWorkOrder(ctx, owner, ev.ActionWorkOrderID)
		if err != nil {
			return fmt.Errorf("%w: work order lookup: %v", errActionSessionIdentity, err)
		}
		expectedWorkspace := order.ResourcePlan.CanonicalWorkspace
		if expectedWorkspace == "" {
			expectedWorkspace = order.Workspace
		}
		if !found || order.ProjectID != project.ID ||
			order.TargetMachine != machineID || order.TargetAgent != ev.Agent ||
			expectedWorkspace != ev.Workspace || order.Attempt != ev.ActionAttempt ||
			order.SessionID != ev.SessionID {
			return errActionSessionIdentity
		}
		if order.State == WorkOrderRunning && order.SessionID == ev.SessionID {
			return nil
		}
		if order.State != WorkOrderDispatching {
			return errActionSessionIdentity
		}
		order.State = WorkOrderRunning
		if _, err := a.actionRuntime.UpdateWorkOrder(ctx, order); err != nil {
			return fmt.Errorf("%w: bind worker: %v", errActionSessionIdentity, err)
		}
		return nil

	default:
		return errActionSessionIdentity
	}
}
