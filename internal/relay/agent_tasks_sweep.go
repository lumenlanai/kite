package relay

import (
	"context"
	"time"

	"go.uber.org/zap"
)

func (a *App) endCompanionAfterSessionRemoval(s Session) {
	a.declared.forget(s.ID) // 会话移除：清掉它的自述与输入记录（牵线 H-3）
	if s.TaskID == "" || a.tasks == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	task, found, err := a.tasks.GetTask(ctx, s.TaskID)
	if err == nil && found {
		a.endEmptyCompanion(ctx, task)
	}
}

// 带代号的行动不被「空行动扫描」结束：会话全没了，它进入「没人主持」，档案与成员名册都在，等用户接着做。

// Only durable removal evidence can prove an action empty. Missing hot rows are
// unknown, and ended rows may still be resumable after daemon reconciliation.
func (a *App) companionRemovalProven(ctx context.Context, task AgentTask) bool {
	if a.sessions == nil || !a.sessions.HydrationReady() {
		return false
	}
	// Most active actions still have their main session; avoid a fleet-wide scan.
	if _, found := a.sessions.Get(task.MainSessionID); found {
		return false
	}
	if a.sessions.HasPendingTaskDispatch(task.ID) || len(a.taskSessions(task.ID)) != 0 {
		return false
	}
	members, err := a.tasks.ListMembers(ctx, task.Owner, task.ID)
	if err != nil {
		return false
	}
	mainRemoved := false
	for _, member := range members {
		if member.RemovedAt == nil {
			return false
		}
		if _, exists := a.sessions.Get(member.SessionID); exists {
			return false
		}
		if member.SessionID == task.MainSessionID {
			mainRemoved = true
		}
	}
	return mainRemoved
}

func (a *App) endEmptyCompanion(ctx context.Context, task AgentTask) {
	if task.hasCodename() {
		a.reconcileCodenameTask(ctx, task)
		return
	}
	if task.EndedAt != nil || !a.companionRemovalProven(ctx, task) {
		return
	}
	if _, err := a.performTaskEnd(ctx, task.Owner, taskEndSpec{TaskID: task.ID, Reason: taskEndSessionsEnded, By: "system"}); err != nil {
		a.log.Warn("relay: 空陪同行动收尾失败，留待重试", zap.String("task", task.ID), zap.Error(err))
	}
}

func (a *App) syncEmptyCompanionTasksThrottled() {
	if a.tasks == nil || a.sessions == nil || !a.sessions.HydrationReady() {
		return
	}
	a.taskEmptySweepMu.Lock()
	defer a.taskEmptySweepMu.Unlock()
	if time.Since(a.taskEmptySweepLast) < time.Minute {
		return
	}
	a.taskEmptySweepLast = time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	// Keep a cursor across bounded runs so a large fleet cannot starve old rows.
	for ctx.Err() == nil {
		rows, err := a.tasks.ListUnendedTasks(ctx, a.taskEmptySweepCursor, 200)
		if err != nil {
			a.log.Warn("relay: 空陪同行动扫描失败", zap.Error(err))
			return
		}
		for _, row := range rows {
			if ctx.Err() != nil {
				return
			}
			a.endEmptyCompanion(ctx, row)
			a.taskEmptySweepCursor = row.ID
		}
		if len(rows) < 200 {
			a.taskEmptySweepCursor = ""
			return
		}
	}
}
