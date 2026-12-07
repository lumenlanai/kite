package relay

import (
	"context"

	"github.com/google/uuid"
)

// 持久生命周期三件套的装配。
//
// 三个 repo 由同一个实现承载（内存版与 MySQL 版各一套），装配在一处，是为了让它们的 owner 隔离、
// 幂等键与状态机始终来自同一份实现——分开装配很容易出现"队列用了 MySQL、工件引用还在内存"这种
// 重启后一半事实消失的组合。

// installLifecycleRepos 按有无 MySQL 选实现。三个字段总非 nil：调用方不必到处判空，
// 而"没配 DB"的后果是重启丢队列，这在 dev 与单测里是可接受的，在生产由部署配置保证不会发生。
func (a *App) installLifecycleRepos(deps AppDeps) {
	lookup := a.workOrderStateLookup()
	if pg, ok := deps.DB.(*MySQLStore); ok && pg != nil {
		repo := NewMysqlLifecycleRepo(pg, lookup)
		a.lifecycle = repo
		a.artifacts = repo
		a.ssotSync = repo
		return
	}
	repo := newMemLifecycleRepo(lookup)
	a.lifecycle = repo
	a.artifacts = repo
	a.ssotSync = repo
}

// workOrderStateLookup 提供「条件里要求的 WorkOrder 状态是否成立」的判定。
// actionRuntime 不可用时返回 found=false，队列据此 fail closed——查不出来不等于条件成立。
func (a *App) workOrderStateLookup() workOrderStateLookup {
	return func(ctx context.Context, owner, workOrderID string) (string, bool, error) {
		if a.actionRuntime == nil {
			return "", false, nil
		}
		order, found, err := a.actionRuntime.GetWorkOrder(ctx, owner, workOrderID)
		if err != nil || !found {
			return "", false, err
		}
		return order.State, true, nil
	}
}

// runLifecycleWorkers 启动持久生命周期执行器与文档应用写回执行器。
//
// 两者都在启动时先对账再干活——这正是「relay 重启后未完成的动作可恢复」那条关闭判据
// 的落点。没有装配持久层时它们各自空转退出，不影响其余功能。
func (a *App) runLifecycleWorkers(ctx context.Context) {
	worker := a.infSAState.lifecycleWorker
	for _, start := range a.startLifecycleExtensions {
		start(ctx, worker)
	}
	if a.agentKeys != nil {
		a.startLoops(ctx, loopPhase("lifecycle.agent.keys"))
	}
	a.startLoops(ctx, loopPhase("lifecycle.lifecycle.worker"))

	// 文档应用写回出口未装配时 Run 会立即返回：没接就是没接，不空转、也不把待写回标成已同步。
	a.startSAJobs(ctx, "deerlight.sync")
}

// lifecycleWorkerName 是租约主人标识。带进程唯一后缀，好让「这条动作现在归谁」在多副本下可辨认。
func (a *App) lifecycleWorkerName() string {
	return "relay-" + uuid.NewString()[:8]
}
