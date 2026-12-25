package relay

import (
	"context"
	"time"

	"github.com/lumenlanai/kite/wire"
)

// sessionSendNowMode uses the capability observed on the session before the machine's discovery result.
func (a *App) sessionSendNowMode(s Session) string {
	acp := isACPSession(s)
	if acp && (a.hub == nil || !a.hub.DaemonSupportsTermDeliverJoin(s.MachineID)) {
		return wire.SendNowNone
	}
	if ro := s.RuntimeOptions; ro != nil && wire.ValidSendNowMode(ro.SendNowMode) {
		return ro.SendNowMode
	}
	agent := s.Agent
	if agent == "" {
		agent = s.Vendor
	}
	if a.registry != nil {
		if info, ok := a.reportedAgentInfo(s.MachineID, agent); ok && info.Caps != nil {
			if wire.ValidSendNowMode(info.Caps.SendNowMode) {
				return info.Caps.SendNowMode
			}
			if acp || !info.Caps.JoinRunningTurn {
				return wire.SendNowNone
			}
		}
	}
	if acp {
		return wire.SendNowNone
	}
	return wire.SendNowTerminalQueue
}

// sessionSendNowInTurn: the turn-end mode that is also read after the agent's current step.
func (a *App) sessionSendNowInTurn(s Session) bool {
	return s.RuntimeOptions != nil && s.RuntimeOptions.SendNowInTurn && a.sessionSendNowMode(s) == wire.SendNowTurnEnd
}

func (a *App) sendNowChanged(before, after Session) bool {
	return a.sessionSendNowMode(before) != a.sessionSendNowMode(after) || a.sessionSendNowInTurn(before) != a.sessionSendNowInTurn(after)
}

func (a *App) pushBusyStaged(s Session) {
	if a.staged == nil || turnStartBlockedReason(s, false) != turnStartBlockedRunning {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if list, err := a.staged.snapshot(ctx, s.ID); err == nil && len(list.Items) != 0 {
		a.pushStaged(s.ID, list)
	}
}

func (a *App) pushMachineBusyStaged(machineID string) {
	for _, s := range a.sessions.ListByMachine(machineID) {
		a.pushBusyStaged(s)
	}
}
