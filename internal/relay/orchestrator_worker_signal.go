package relay

import (
	"context"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

// 执行智能体的兜底完成信号（relay 侧）。
//
// 🔴 领队空等的根因之一：worker 一轮跑完但没调提交报告工具时，relay 一个行动事件都不产生。
// 领队要么等满超时，要么永远停在等待里；而这条 PTY 明明已经安静下来了。这里把两件**能观测到的
// 事实**如实写进行动收件箱并唤醒等待者：这一轮停了（worker_turn_idle）、它卡在等人（worker_blocked）。
// 两者都**不改工单状态**——是否算做完、是否要转人工，仍由报告与领队决策决定。

// emitWorkerTurnIdle 在执行智能体一轮结束时记一条兜底事件。
func (a *App) emitWorkerTurnIdle(session Session, generation string) {
	now := time.Now().UTC()
	key := "worker-turn-idle:" + session.ID + ":" + uint32String(session.ActionAttempt) + ":"
	if generation != "" {
		key += generation
	} else {
		// 旧 daemon 没有逐轮标识：退到秒级时间锚。同一轮的重放收敛，后续轮不会被误吞。
		key += now.Format("20060102T150405Z")
	}
	a.appendWorkerSignal(session, InboxWorkerTurnIdle, "worker_turn_ended_without_report", key)
}

// emitWorkerBlocked 在执行智能体卡在原生提示上等人时记一条兜底事件。
func (a *App) emitWorkerBlocked(session Session) {
	key := "worker-blocked:" + session.ID + ":" + uint32String(session.ActionAttempt) + ":" +
		time.Now().UTC().Format("20060102T150405Z")
	a.appendWorkerSignal(session, InboxWorkerBlocked, "worker_waiting_on_a_person", key)
}

func (a *App) appendWorkerSignal(session Session, signalType, reason, idempotencyKey string) {
	if a.actionRuntime == nil ||
		session.ActionRole != wire.ActionRoleWorker ||
		session.ActionProjectID == "" ||
		session.ActionWorkOrderID == "" ||
		session.ActionAttempt == 0 {
		return
	}
	owner, owned, err := lookupMachineOwner(a.authn, session.MachineID)
	if err != nil || !owned || owner == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	event, created, err := a.actionRuntime.AppendWorkerSignal(ctx, WorkerSignal{
		Owner: owner, ProjectID: session.ActionProjectID,
		WorkOrderID: session.ActionWorkOrderID, Attempt: session.ActionAttempt,
		SessionID: session.ID, Type: signalType, Reason: reason,
		IdempotencyKey: idempotencyKey, Now: time.Now().UTC(),
	})
	if err != nil {
		a.log.Warn("relay: 执行智能体兜底事件写入失败",
			zap.String("session", session.ID), zap.String("signal", signalType), zap.Error(err))
		return
	}
	if created {
		a.notifyActionInbox(event)
	}
}
