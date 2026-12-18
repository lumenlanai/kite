package relay

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

type phaseStartPending struct {
	sessionID string
	runID     string
}

func phaseStartKey(machineID, requestID string) string { return machineID + "\x00" + requestID }

// agentEchoesRunID reports whether the target agent on this machine echoes the relay's runId
// in its lifecycle frames. It reads the unfiltered report (ReportedAgents), never the
// viewer-scoped Agents, so the run mode cannot depend on who is looking (D2).
func (a *App) agentEchoesRunID(machineID, agent string) bool {
	machine, ok := a.registry.Get(machineID)
	if !ok {
		return false
	}
	for _, reported := range machine.ReportedAgents {
		if reported.Name == agent {
			return reported.RunIDEcho
		}
	}
	return false
}

// startRunIDEchoDaemon 是新建会话真正回带 runId 的第一个 daemon 基线。 的 daemon 声明了
// runIdEcho，但新建会话那一路的 session.started 漏带 runId，relay 按 missing_run_id 丢弃，会话永远起不来
// 。恢复会话那一路在 上回带正确，所以只有新建按版本降级。
const startRunIDEchoDaemon = "0.26.15"

const resumeRunIDEchoDaemon = "0.26.14"

func (a *App) resumeEchoesRunID(machineID string) bool {
	machine, ok := a.registry.Get(machineID)
	return ok && versionAtLeast(machine.DaemonVersion, resumeRunIDEchoDaemon)
}

// startEchoesRunID：新建会话是否走带 runId 的生命周期。低于 startRunIDEchoDaemon 的 daemon 一律走 legacy，
// 与它的声明无关；读不出版本同样按 legacy（legacy 是所有旧 daemon 都走得通的那条路）。
func (a *App) startEchoesRunID(machineID, agent string) bool {
	machine, ok := a.registry.Get(machineID)
	if !ok || !versionAtLeast(machine.DaemonVersion, startRunIDEchoDaemon) {
		return false
	}
	return a.agentEchoesRunID(machineID, agent)
}

// preparePhaseStart is called under machine admission, before the frame is sent.
// Older daemons without preallocated-initial-delivery support keep their legacy path.
func (a *App) preparePhaseStart(machineID string, f wire.Frame) (wire.Frame, string, phaseStartPending, error) {
	if f.Type != wire.TypeSessionStart || !a.hub.DaemonSupportsInitialDelivery(machineID) {
		return f, "", phaseStartPending{}, nil
	}
	var start wire.SessionStart
	if err := f.Decode(&start); err != nil {
		return f, "", phaseStartPending{}, err
	}
	// Shell uses a separate daemon spawn path which does not accept a requested ID.
	if start.Kind == wire.SessionKindShell {
		return f, "", phaseStartPending{}, nil
	}
	if start.RequestedSessionID == "" {
		start.RequestedSessionID = "s_" + uuid.NewString()
	}
	if start.RequestID == "" {
		start.RequestID = "start-" + uuid.NewString()
	}
	if _, exists := a.sessions.Get(start.RequestedSessionID); !exists && a.terminalFinalizationOutbox != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		finalized, err := a.terminalFinalizationOutbox.HasSession(ctx, start.RequestedSessionID)
		cancel()
		if err != nil || finalized {
			return f, "", phaseStartPending{}, fmt.Errorf("session identity unavailable")
		}
	}
	start.MachineID = machineID
	legacy := !a.startEchoesRunID(machineID, start.Agent)
	prepared, _, err := a.sessions.prepareSession(start, legacy)
	if err != nil {
		return f, "", phaseStartPending{}, err
	}
	key := phaseStartKey(machineID, start.RequestID)
	pending := phaseStartPending{sessionID: prepared.ID, runID: prepared.RunID}
	a.phaseStarts.Store(key, pending)
	updated, err := wire.NewFrame(f.Type, start)
	if err != nil {
		a.failPhaseStart(machineID, start.RequestID)
		return f, "", phaseStartPending{}, err
	}
	if !legacy {
		updated, err = withPhaseStartRunID(updated, prepared.RunID)
		if err != nil {
			a.failPhaseStart(machineID, start.RequestID)
			return f, "", phaseStartPending{}, err
		}
	}
	if err := a.publishCurrentPhase(prepared.ID); err != nil {
		a.failPhaseStart(machineID, start.RequestID)
		return f, "", phaseStartPending{}, fmt.Errorf("publish preparing: %w", err)
	}
	a.broadcastFleet()
	return updated, start.RequestID, pending, nil
}

func withPhaseStartRunID(f wire.Frame, id string) (wire.Frame, error) {
	var payload map[string]json.RawMessage
	if err := json.Unmarshal(f.Payload, &payload); err != nil {
		return f, err
	}
	identity, err := json.Marshal(id)
	if err != nil {
		return f, err
	}
	payload["runId"] = identity
	f.Payload, err = json.Marshal(payload)
	return f, err
}

func retainPhaseStartRunID(original, prepared wire.Frame) (wire.Frame, error) {
	if original.Type != wire.TypeSessionStart {
		return prepared, nil
	}
	id := phaseFrameRunID(original)
	if id == "" || id == "\x00" {
		return prepared, nil
	}
	return withPhaseStartRunID(prepared, id)
}

func (a *App) finishPhaseStart(machineID, requestID, sessionID string) {
	if strings.HasPrefix(requestID, "mcp_shell_") {
		if session, ok := a.sessions.Get(sessionID); ok && session.Kind == wire.SessionKindShell && session.MachineID == machineID {
			a.notifyDeviceShellStart(machineID, requestID, sessionID, "")
		}
	}
	key := phaseStartKey(machineID, requestID)
	if entry, ok := a.phaseStarts.Load(key); ok && entry.(phaseStartPending).sessionID == sessionID {
		a.phaseStarts.CompareAndDelete(key, entry)
	}
	a.finishUpgradeActionResume(sessionID, "ok", "")
}

func (a *App) failPhaseStart(machineID, requestID string, reasons ...string) {
	reason := wire.DSRErrorStartFailed
	if len(reasons) > 0 && reasons[0] != "" {
		reason = reasons[0]
	}
	entry, ok := a.phaseStarts.LoadAndDelete(phaseStartKey(machineID, requestID))
	if !ok {
		return
	}
	pending := entry.(phaseStartPending)
	lock := a.sessions.sessionWriteLock(pending.sessionID)
	lock.Lock()
	s, exists := a.sessions.Get(pending.sessionID)
	changed := false
	var err error
	if exists && s.RunID == pending.runID && s.Phase == wire.PhasePreparing {
		changed, _, err = a.sessions.doneDurableLocked(s.ID, reason, false)
	}
	lock.Unlock()
	if err != nil {
		a.phaseStarts.LoadOrStore(phaseStartKey(machineID, requestID), pending)
		a.log.Warn("relay: 保存启动失败状态失败", zap.Error(err))
		return
	}
	if changed {
		a.failStartingDeliveries(pending.sessionID, startDeliveryReason(reason))
		_ = a.publishCurrentPhase(pending.sessionID)
		a.broadcastFleet()
	}
}

// Bind failure to the current preparing request. ACP keeps its durable request ID;
// PTY may use an empty ID, which must still settle an authenticated startup failure.
func (a *App) failPreparingResume(machineID, sessionID, requestID string, endCode ...string) error {
	lock := a.sessions.sessionWriteLock(sessionID)
	lock.Lock()
	s, ok := a.sessions.Get(sessionID)
	changed := false
	var err error
	if ok && s.MachineID == machineID && s.Phase == wire.PhasePreparing && ((s.PendingResumeRequestID != "" && s.PendingResumeRequestID == requestID) || (s.PendingResumeRequestID == "" && requestID == "" && s.StartRequestID == "")) {
		code := wire.DSRErrorStartFailed
		if len(endCode) != 0 {
			code = endCode[0]
		}
		changed, _, err = a.sessions.doneDurableLocked(sessionID, code, true)
	}
	lock.Unlock()
	if err != nil {
		return err
	}
	if changed {
		if err := a.publishCurrentPhase(sessionID); err != nil {
			return err
		}
		a.broadcastFleet()
	}
	return nil
}

func (a *App) closeFailedResumeLocked(machineID, sid, requestID, code string, phaseEnded bool) bool {
	previous, found := a.sessions.Get(sid)
	wasPreparing := found && (phaseEnded || previous.Phase == wire.PhasePreparing)
	if wasPreparing {
		a.sessions.SetResumeFailure(sid, code)
		a.finishUpgradeActionResume(sid, "failed", code)
	}
	if !phaseEnded {
		var endCode []string
		if code == "resume_no_response" {
			endCode = append(endCode, code)
		}
		if err := a.failPreparingResume(machineID, sid, requestID, endCode...); err != nil {
			a.log.Warn("relay: 保存续接失败状态失败", zap.String("session", sid), zap.Error(err))
			return false
		}
	}
	a.resumeInflight.clear(sid)
	if _, err := a.sessions.ClearPendingResume(sid, ""); err != nil {
		a.log.Warn("relay: 续接失败后清 pending 失败", zap.String("session", sid), zap.Error(err))
	}
	current, found := a.sessions.Get(sid)
	return wasPreparing && found && current.EndedAt != nil && !a.isPermissionSwitching(sid)
}
