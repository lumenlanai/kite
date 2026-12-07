package relay

import (
	"context"
	"time"

	"github.com/lumenlanai/kite/kit/agenttext"

	"github.com/lumenlanai/kite/wire"
)

type actionLeadTarget struct {
	workspace      string
	policy         *wire.WorkspacePolicy
	permissionMode wire.PermissionMode
}

func (a *App) prepareActionLeadTarget(
	ctx context.Context,
	owner string,
	snapshot ActionOrchestratorSnapshot,
) (actionLeadTarget, error) {
	// 领队能力先于一切副作用判定：主持不了行动的智能体放它起来，
	// 只会让行动停在进行中而无人推进。设置面已拒过一次，这里是**起会话前**的兜底。
	if err := a.leadCapabilityError(snapshot.MachineID, snapshot.Agent); err != nil {
		return actionLeadTarget{}, err
	}
	fleet := a.buildFleetSnapshotFor(owner)
	leadAvailable := false
	for _, machine := range fleet.Machines {
		if machine.ID != snapshot.MachineID || !machine.Online {
			continue
		}
		for _, agent := range machine.Agents {
			if agent.Name == snapshot.Agent && agent.Installed {
				leadAvailable = true
				break
			}
		}
	}
	if !leadAvailable {
		return actionLeadTarget{}, actionError("orchestrator_unavailable", agenttext.T(agenttext.ZH, "d1.legacy.host_offline", nil))
	}
	if allowed, code, message := a.evaluateAgentSessionStart(owner, snapshot.MachineID); !allowed {
		return actionLeadTarget{}, actionError(code, message)
	}
	resolved, err := a.resolveActionWorkspace(
		ctx, owner, snapshot.MachineID, snapshot.Workspace, "",
	)
	if err != nil {
		return actionLeadTarget{}, actionError(
			"workspace_invalid", agenttext.T(agenttext.ZH, "d1.legacy.workspace_unconfirmed", nil)+err.Error(),
		)
	}
	scope, active, err := a.effectiveScope(owner, snapshot.MachineID)
	if err != nil || !active || !scope.AllowsAgent(snapshot.Agent) ||
		!scope.AllowsWorkspace(resolved.CanonicalWorkspace) {
		return actionLeadTarget{}, actionError("scope_denied", agenttext.T(agenttext.ZH, "d1.legacy.host_scope", nil))
	}
	policy, valid := workspacePolicyFromScope(scope)
	if !valid || !a.daemonCanEnforceWorkspacePolicy(snapshot.MachineID, policy) {
		return actionLeadTarget{}, actionError("workspace_jail_required", agenttext.T(agenttext.ZH, "d1.legacy.workspace_jail", nil))
	}
	return actionLeadTarget{
		workspace:      resolved.CanonicalWorkspace,
		policy:         policy,
		permissionMode: permissionModeFromScope(scope, snapshot.Agent, false),
	}, nil
}

func actionSingleFlightKey(owner, projectID string) string {
	return owner + "\x00" + projectID
}

// runActionSingleFlight serializes an explicit legacy arrangement request.
func (a *App) runActionSingleFlight(owner string, project ActionProject, round func(context.Context), afterRelease func()) {
	if a.actionRuntime == nil || project.ID == "" {
		return
	}
	key := actionSingleFlightKey(owner, project.ID)
	gate := &actionSingleFlightGate{released: make(chan struct{})}
	if _, running := a.actionHarnessRunning.LoadOrStore(key, gate); running {
		return
	}
	go func() {
		func() {
			defer func() { a.actionHarnessRunning.Delete(key); close(gate.released) }()
			ctx, cancel := context.WithTimeout(a.backgroundParent(), actionSingleFlightBudget())
			defer cancel()
			round(ctx)
		}()
		if afterRelease != nil {
			afterRelease()
		}
	}()
}

// Waiters use released to observe completion without polling.
type actionSingleFlightGate struct{ released chan struct{} }

const (
	// actionHarnessReleaseWait 是「等被打断的那一轮真的退出」的上界。
	actionHarnessReleaseWait = 15 * time.Second
	// singleFlightHeadroom 是一次推进在那次领队调用之外还要留的余量：
	// 落库、发通知、必要时紧接着派一批活。
	singleFlightHeadroom = 2 * time.Minute
)

// actionSingleFlightBudget 是一次后台推进（或重拆）的总预算。
//
// 它**必须罩得住最长的那次领队调用**，否则外层会先把里层砍掉。
//
// 这一版把领队预算改成随思考深度伸缩，最深那档到 10 分钟；而这里原本写死 8 分钟——
// 于是 xhigh 的领队仍然会被砍，只是从第 180 秒挪到第 480 秒，代码门、视觉门、真机门
// 全绿也照样发现不了：三门验的都不是「两层预算谁先到」。
//
// 所以它跟着领队预算算，而不是各写各的数：改 headlessLeadTimeout 时这里自动跟上。
func actionSingleFlightBudget() time.Duration {
	return leadTimeoutForEffort("xhigh") + singleFlightHeadroom
}

// afterActionSingleFlight 等单飞门放开之后跑一件事，等不到就交给对账兜底。
//
// 提出来是因为**不止推进要等这道门**：重拆（kickActionReplan）走的是同一把锁，
// 而它此前直接 kick，门被占着时就静默什么都不做——用户答的那句「换个做法」
// 于是既没重拆、也没有任何反馈。
func (a *App) afterActionSingleFlight(released <-chan struct{}, run func()) {
	go func() {
		parent := a.backgroundParent()
		deadline := time.NewTimer(actionHarnessReleaseWait)
		defer deadline.Stop()
		select {
		case <-released:
			run()
		case <-deadline.C:
		case <-parent.Done():
		}
	}()
}

// actionSingleFlightGate 报告这场行动此刻有没有一轮在跑，在跑的话给出「放开时会被关掉」的那个 chan。
func (a *App) actionSingleFlightGate(owner, projectID string) (<-chan struct{}, bool) {
	value, running := a.actionHarnessRunning.Load(actionSingleFlightKey(owner, projectID))
	if !running {
		return nil, false
	}
	gate, ok := value.(*actionSingleFlightGate)
	if !ok {
		return nil, false
	}
	return gate.released, true
}

// SetBackgroundContext 由 main 在起任何后台 worker 之前调用一次。
func (a *App) SetBackgroundContext(ctx context.Context) {
	a.backgroundCtx = ctx
}

// backgroundParent 是后台单飞 goroutine 的父 ctx。
func (a *App) backgroundParent() context.Context {
	if a.backgroundCtx != nil {
		return a.backgroundCtx
	}
	return context.Background()
}
