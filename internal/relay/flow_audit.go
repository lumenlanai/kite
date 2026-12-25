package relay

import (
	"encoding/json"
	"time"

	"github.com/lumenlanai/kite/wire"
)

// What is written down about flows: which flow, run or grant, and who. Never an
// input's value, a script or a key.
func (a *App) auditFlow(kind AuditKind, owner, sessionID, target string, detail map[string]any) {
	if a.audit == nil {
		return
	}
	raw, _ := json.Marshal(detail)
	a.audit.Log(AuditEntry{At: time.Now().UTC(), Kind: kind, Actor: owner, SessionID: sessionID, Target: target, Result: "ok", Detail: string(raw)})
}

// auditFlowRun notes a step in a run's life. by is who did it; a run the engine
// ends has nobody.
func (a *App) auditFlowRun(kind AuditKind, by wire.OpsActor, run flowRun, frozen flowFrozen) {
	detail := map[string]any{"runId": run.ID, "flowId": run.FlowID, "flowVersion": run.Version, "app": frozen.App,
		"kind": run.Kind, "productId": run.ProductID, "state": run.State}
	if by.Kind != "" {
		detail["by"] = by.Kind
	}
	if run.GrantID != "" {
		detail["grantId"] = run.GrantID
	}
	a.auditFlow(kind, run.Owner, by.SessionID, run.ID, detail)
}

func (a *App) auditFlowGrant(owner, change string, g wire.FlowGrant) {
	a.auditFlow("flow.grant_changed", owner, "", g.GrantID, map[string]any{
		"grantId": g.GrantID, "flowId": g.FlowID, "flowVersion": g.FlowVersion, "change": change})
}
