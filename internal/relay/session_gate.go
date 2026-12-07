package relay

import (
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/agenttext"
)

// 对本人机器检查会话启动策略，在投递命令前回传提供方的拒绝原因。
func (a *App) guardSessionStart(actor, machineID string, requestID ...string) bool {
	code, message := a.sessionStartDenial(actor, machineID)
	if code == "" {
		return true
	}
	a.emitStartDenied(machineID, code, message, requestID...)
	return false
}

func (a *App) sessionStartDenial(actor, machineID string) (code, message string) {
	if isDevEscapeActor(actor) {
		return "", ""
	}
	strictOwner, ownerErr := a.ownsMachineStrictChecked(actor, machineID)
	if ownerErr != nil {
		return "auth_unavailable", agenttext.T(agenttext.ZH, "relay.machine_owner_unavailable", nil)
	}
	if !strictOwner {
		return "", ""
	}
	allowed, code, msg := a.evaluateGate(ext.GateSessionStart, actor, machineID)
	if allowed {
		return "", ""
	}
	a.audit.Log(AuditEntry{Kind: a.gateAuditText().DeniedKind, MachineID: machineID, Actor: actor, Detail: "denied: " + code})
	if observer, ok := a.gateProvider().(interface{ LogSessionStartDenied(string, string, string) }); ok {
		observer.LogSessionStartDenied(actor, machineID, code)
	} else {
		a.log.Info(ext.GateSessionStart, zap.String("actor", actor), zap.String("machine", machineID), zap.String("reason", code))
	}
	return code, msg
}

func (a *App) gateAuditText() ext.GateAuditText {
	return gateAuditLabels(a.plugins)
}

func gateAuditLabels(plugins []ext.RelayPlugin) ext.GateAuditText {
	for _, p := range plugins {
		if labels, ok := p.(interface{ GateAuditText() ext.GateAuditText }); ok {
			return labels.GateAuditText()
		}
	}
	return ext.GateAuditText{DeniedKind: "operation.denied", Suspended: "suspended ", Resumed: "resumed "}
}
