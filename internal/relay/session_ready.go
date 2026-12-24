package relay

import (
	"context"
	"fmt"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

// sessionStartHandled 在一次 session.started 处理完、生命周期锁都放开之后收尾：同步续接沿用的档，放掉起会话的名额，
// 再看有没有等着的升级。
func (a *App) sessionStartHandled(machineID, sid string) {
	a.confirmPermissionResume(sid)
	a.upgradeScheduler.completeStart(machineID)
	a.wakeUpgrade(machineID)
}

func (a *App) applySessionReady(machineID string, ev wire.SessionReady) error {
	if err := a.applySessionReadyFact(machineID, ev); err != nil {
		return err
	}
	a.confirmPermissionResume(ev.SessionID)
	// daemon 此刻一定已登记该会话：把观众态再发一次，补上登记前被丢的那一帧（不看边沿记忆）。
	a.viewers.refreshSession(ev.SessionID)
	go a.onContainerConversationReady(a.backgroundParent(), machineID, ev)
	return nil
}

// A ready fact is emitted after the child's input path is registered. The earlier
// session.started is a durable routability reservation and cannot release messages.
func (a *App) applySessionReadyFact(machineID string, ev wire.SessionReady) error {
	unlockMachine := a.lockMachineLifecycle(machineID)
	defer unlockMachine()
	unlock := a.lockSessionLifecycle(ev.SessionID)
	defer unlock()
	s, ok := a.sessions.Get(ev.SessionID)
	if !ok {
		return fmt.Errorf("session.ready awaiting registration: %s", ev.SessionID)
	}
	if conn, connected := a.hub.DaemonConn(machineID); connected && conn.eventAckCap && ev.RunID != "" && s.MachineID == machineID {
		if s.EndedAt != nil || s.RunID != ev.RunID || a.resumeRuns.get(s.ID, ev.RunID).state == resumeRunCanceling {
			a.killDaemonRun(machineID, s.ID, ev.RunID)
			return nil
		}
	}
	if !a.phaseFrameAllowed(machineID, ev.SessionID, ev.RunID, wire.TypeSessionReady) {
		return nil
	}
	preparing := s.Phase == wire.PhasePreparing
	if preparing {
		if err := a.transitionAndPublish(s.ID, phaseStarted, "", "", nil); err != nil {
			return err
		}
	}
	a.resumeRuns.advance(s.ID, ev.RunID, resumeRunEstablished, time.Time{})
	a.noteSessionStartSuccess(machineID, ev.SessionID, ev.RequestID)
	a.finishPhaseStart(machineID, ev.RequestID, ev.SessionID)
	a.initialSessionStarted(machineID, ev.SessionID)
	a.wakeSessionDeliveries(ev.SessionID)
	a.permissionReconciled(machineID) // 重启前换到一半的：对账时还在启动，就绪后再判一次
	if preparing {
		a.attachReadyLane(s)
		saNotifySessionSA(a.sessions, s.ID)
	}
	return nil
}

func (a *App) failStartingDeliveries(sid, reason string) {
	// 换权限期间续接失败还会回滚，消息先留着；两档都没起来时由那条流程收口后再调一次。
	if a.permissionHeld(sid) {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	unlock, err := a.deliveryLanes.LockCtx(ctx, sid)
	if err != nil {
		return
	}
	defer unlock()
	s, _ := a.sessions.Get(sid)
	rows, err := a.deliveries.list(ctx, "", sid, true)
	if err != nil {
		return
	}
	for i := range rows {
		if rows[i].Generation == "" && (rows[i].Reason == wire.WaitStart || rows[i].Initial) {
			why := reason
			if rows[i].Source == "resume" {
				why = "resume_not_started"
			}
			a.failDeliveryAs(ctx, &rows[i], s, why, wire.DeliverFailed)
			a.deliveryWake(rows[i])
		}
	}
}

// Registration with AwaitReady is only a routing reservation. Only the daemon's
// ready fact (or a legacy post-spawn started fact) makes startup success sticky.
func (a *App) noteSessionStartSuccess(machineID, sid, request string) {
	if previous := a.startOutcomes.note(request, startOutcomeStarted); previous == startOutcomeError {
		if a.metrics != nil {
			a.metrics.startOutcomeFlip.WithLabelValues("error_then_started").Inc()
		}
		a.log.Info("relay: 同一 requestId 先报失败、后到成功，按成功收口", zap.String("machine", machineID), zap.String("session", sid), zap.String("request", request))
	}
}
