package relay

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	sessiontools "github.com/lumenlanai/kite/mcptools"
)

func (a *App) publishAgentKeyState(owner string) {
	// Synchronous: the request changing P1 cannot finish before its fleet snapshot is enqueued.
	a.broadcastFleetNow()
	ctx, cancel := context.WithTimeout(context.Background(), runtimeTicketTimeout)
	defer cancel()
	o, err := a.agentKeys.repo.View(ctx, owner)
	if err != nil {
		return
	}
	// Notify every caller of a live/recent key decision. Event storage dedupes by
	// caller+machine+actual projection+owner seq, so ordinary polling is quiet.
	callers := map[string]bool{}
	for _, op := range o.Operations {
		if op.Invocation != nil && op.Invocation.Caller != "" {
			callers[op.Invocation.Caller] = true
		}
		if op.Card != nil && op.Caller != "" {
			callers[op.Caller] = true
		}
	}
	for _, m := range a.registry.List() {
		actual, ok, e := lookupMachineOwner(a.authn, m.ID)
		if e != nil || !ok || actual != owner {
			continue
		}
		m.SupportedAgents = buildSupportedAgents(m.ReportedAgents)
		a.enrichAgentKeyMachine(owner, &m)
		for _, view := range m.SupportedAgents {
			if view.KeyResult == nil {
				continue
			}
			for caller := range callers {
				var sess *Session
				credential := caller
				if strings.HasPrefix(caller, "session:") {
					if found, ok := a.sessions.Get(strings.TrimPrefix(caller, "session:")); ok {
						sess = &found
					}
					credential = ""
				}
				detail := map[string]any{"machineId": m.ID, "result": view.KeyResult}
				a.emitLoopEvent(owner, sessiontools.EventAgentKeyState, sess, "", credential, detail, "agent-key-state:"+agentKeyHash([]any{caller, m.ID, a.agentKeys.answer(owner), view.KeyResult}))
			}
		}
	}
}

func (a *App) listAgentKeyDecisions(ctx context.Context, owner string, pending bool, kind string) ([]decisionView, error) {
	ops, err := a.agentKeys.Decisions(ctx, owner, pending)
	if err != nil {
		return nil, err
	}
	out := []decisionView{}
	for _, op := range ops {
		if kind == "all" || op.Card.Kind == kind {
			out = append(out, agentKeyDecisionView(op))
		}
	}
	return out, nil
}

func (a *App) dismissAgentKeyDecisionHTTP(c *gin.Context, owner, id string) {
	if !a.isUserWebSession(c) && !a.appOwner(c, scopeApprovalsWrite) {
		c.JSON(http.StatusForbidden, gin.H{"error": "execution_denied"})
		return
	}
	if err := a.agentKeys.DismissDecision(c.Request.Context(), owner, id); err != nil {
		status := http.StatusConflict
		if err == errAgentKeyNotFound {
			status = http.StatusNotFound
		}
		c.JSON(status, gin.H{"error": err.Error()})
		return
	}
	// 收卡只要写权限，成功后直接回这张卡，不再过读权限。
	a.writeAgentKeyDecision(c, owner, id)
}

func (a *App) agentKeyToolGet(ctx context.Context, c agentCredential, id string) (any, error) {
	op, err := a.agentKeys.Decision(ctx, c.Owner, id)
	if err != nil {
		return nil, err
	}
	if !agentToolAllowed(c, sessiontools.GetAgentKeyStatus) {
		return nil, errAgentKeyNotFound
	}
	return map[string]any{"decisionId": id, "status": op.Card.Status, "kind": op.Card.Kind, "agentKey": op.Card, "actionable": false}, nil
}

// Keep imported JSON limited to metadata; no alternate answer/value route.
func (a *App) agentKeyCardStop(ctx context.Context, owner string, in agentKeyStopRequest) (agentKeyCardRecord, error) {
	kind := "direct"
	if a.decisionHooks().DecisionRoute(in.OperationID) == decisionRouteAgentKey {
		op, err := a.agentKeys.Decision(ctx, owner, in.OperationID)
		if err != nil {
			return op, err
		}
		if op.Kind != "card" || op.BindingID != in.BindingID {
			return op, errAgentKeyConflict
		}
		kind = "card"
	}
	op, err := a.agentKeys.Stop(ctx, owner, kind, in)
	if err != nil {
		return op, err
	}
	if kind == "card" {
		switch op.State {
		case "committing":
			return op, fmt.Errorf("request_unavailable")
		case "superseded", "declined", "expired":
			return op, errAgentKeyConflict
		}
	}
	return op, nil
}
