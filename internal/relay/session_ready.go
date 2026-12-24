package relay

import (
	"context"
	"fmt"
	"slices"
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
	if a.ignoreEndedStart(machineID, ev.SessionID, ev.RunID) {
		return nil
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
		if deliveryPending(rows[i]) && rows[i].Generation == "" && (rows[i].Reason == wire.WaitStart || rows[i].Initial) {
			why := reason
			if rows[i].Source == "resume" {
				why = "resume_not_started"
			}
			a.failDeliveryAs(ctx, &rows[i], s, why, wire.DeliverFailed)
			a.deliveryWake(rows[i])
		}
	}
}

func startDeliveryReason(code string) string {
	switch code {
	case "agent_exited":
		return "agent_exited"
	case "start_cancelled":
		return "session_ended"
	case "":
		return "start_failed"
	default:
		return code // keep the daemon's own reason, such as agent_spawn_failed
	}
}

func (a *App) closeStartingOffline(snapshot Session) (bool, error) {
	unlockMachine := a.lockMachineLifecycle(snapshot.MachineID)
	machineLocked := true
	defer func() {
		if machineLocked {
			unlockMachine()
		}
	}()
	unlock := a.lockSessionLifecycle(snapshot.ID)
	defer unlock()
	s, found := a.sessions.Get(snapshot.ID)
	if !found || s.RunID != snapshot.RunID || s.MachineID != snapshot.MachineID {
		return false, nil
	}
	if s.EndedAt != nil {
		return true, nil
	}
	if s.Phase != wire.PhasePreparing || a.hub.DaemonOnline(s.MachineID) {
		return false, nil
	}
	changed, _, err := a.sessions.DoneDurable(s.ID, wire.SessionEndCloseForced, false)
	if err != nil || !changed {
		return false, err
	}
	if s.RunID != "" {
		a.pendingStartKills.Store(s.ID, s.RunID)
	}
	if s.StartRequestID != "" {
		a.phaseStarts.CompareAndDelete(phaseStartKey(s.MachineID, s.StartRequestID), phaseStartPending{sessionID: s.ID, runID: s.RunID})
	}
	a.failStartingDeliveries(s.ID, "session_ended")
	// Finalization may wait on storage; keep only the session lock so a
	// reconnecting daemon's admission is not held behind it.
	machineLocked = false
	unlockMachine()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := a.finalizeAndConvergeEndedSessionLocked(ctx, s.ID, wire.SessionEndCloseForced, "", notifySessionOwner); err != nil {
		a.log.Warn("offline startup closed before finalization completed", zap.String("session", s.ID), zap.Error(err))
	}
	return true, nil
}

func (a *App) ignoreEndedStart(machineID, sid, runID string) bool {
	s, ok := a.sessions.Get(sid)
	if !ok || runID == "" || s.RunID != runID || s.MachineID != machineID || s.EndedAt == nil {
		return false
	}
	if conn, ok := a.hub.DaemonConn(machineID); ok {
		a.sendStartClose(conn, sid, runID)
	}
	return true
}

func (a *App) sendStartClose(conn *wsConn, sid, runID string) bool {
	cmd := wire.SessionKill{SessionID: sid, RunID: runID, RequestID: "start-close:" + runID}
	if !conn.runCancelCap {
		cmd.RunID = "" // an old daemon closes by session only, as in killDaemonRun
	}
	frame, err := wire.NewFrame(wire.TypeSessionKill, cmd)
	return err == nil && a.hub.sendToDaemonConn(conn, frame)
}

func (a *App) deliverPendingStartKills(machineID string, conn *wsConn, hello wire.Hello) {
	unlock := a.lockMachineLifecycle(machineID)
	defer unlock()
	reported := make(map[string]string, len(hello.StartingRuns)+len(hello.RunningRuns))
	for _, run := range slices.Concat(hello.StartingRuns, hello.RunningRuns) {
		reported[run.SessionID] = run.RunID
		if want, ok := a.pendingStartKills.Load(run.SessionID); ok && want == run.RunID && a.hub.isCurrentDaemon(machineID, conn) {
			if s, found := a.sessions.Get(run.SessionID); found && s.MachineID == machineID && a.sendStartClose(conn, run.SessionID, run.RunID) {
				a.pendingStartKills.CompareAndDelete(run.SessionID, want)
			}
		}
	}
	// The daemon no longer has these runs (for example it restarted), so there
	// is nothing left to close.
	a.pendingStartKills.Range(func(key, want any) bool {
		sid, _ := key.(string)
		s, found := a.sessions.Get(sid)
		if !found || s.MachineID == machineID && reported[sid] != want {
			a.pendingStartKills.CompareAndDelete(key, want)
		}
		return true
	})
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

// closeStartingOfflineFor answers a close of a session that is still starting
// while its daemon is offline. handled is false when the close should take the
// normal route to the daemon.
func (a *App) closeStartingOfflineFor(actor string, origin *wsConn, cmd wire.SessionKill, machineID string) (code string, handled bool) {
	cur, found := a.sessions.Get(cmd.SessionID)
	if !found || cur.Phase != wire.PhasePreparing || a.hub.DaemonOnline(machineID) {
		return "", false
	}
	closed, err := a.closeStartingOffline(cur)
	if err == nil && !closed {
		return "", false
	}
	reply := wire.SessionKillResult{RequestID: cmd.RequestID, SessionID: cmd.SessionID, Status: wire.SessionKillAccepted}
	if err != nil {
		a.log.Warn("could not close offline startup", zap.String("session", cmd.SessionID), zap.Error(err))
		reply.Status, reply.Code = wire.SessionKillFailed, "close_unconfirmed"
	}
	a.emitKillResult(origin, actor, reply)
	return reply.Code, true
}
