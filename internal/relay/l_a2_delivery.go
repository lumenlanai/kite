package relay

import (
	"context"
	"time"

	"go.uber.org/zap"

	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

// Internal answers use the same carrier and input gates as externally submitted
// messages. The stable id anchors retries to one persistent delivery.
func (a *App) sendInternalSessionMessage(ctx context.Context, owner, sid, machine, id, text string) bool {
	s, ok := a.sessions.Get(sid)
	if !ok || !s.Running || s.MachineID != machine {
		return false
	}
	if acceptsDelivery(s) {
		_, err := a.queueSessionDelivery(ctx, owner, sid, "internal:"+agentKeyHash(id), text, "system", nil, deliveryOpts{})
		return err == nil
	}
	f, err := wire.NewFrame(wire.TypeSessionPrompt, wire.SessionPrompt{SessionID: sid, Text: text})
	return err == nil && a.routeToDaemon(machine, f)
}

// Only pre-delivery DSH prompts have no delivery row. A delivery-owned turn may
// still be executing across a network reconnect and must be left intact.
func (a *App) reconcileDSHOrphanTurn(sid string) {
	s, ok := a.sessions.Get(sid)
	if !ok || !dshACPSession(s) {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	unlock, err := a.deliveryLanes.LockCtx(ctx, sid)
	if err != nil {
		return
	}
	defer unlock()
	generation, complete := a.sessions.LatestTurnGeneration(sid)
	if !complete || generation == "" || !a.sessions.HasUnconsumedTurnGeneration(sid, generation) {
		return
	}
	owned, err := a.deliveries.hasGeneration(ctx, sid, generation)
	if err != nil || owned {
		return
	}
	a.cancelTurnStartedWith(turnStartBoundary{SessionID: sid, MachineID: s.MachineID, Generation: generation}, "interrupted", "")
}

func (a *App) noteDSHMemberKeyMissing(ctx context.Context, s Session) {
	if a.agentKeys == nil || !dshACPSession(s) || s.TaskID == "" {
		return
	}
	task, ok, err := a.tasks.GetTask(ctx, s.TaskID)
	if err != nil || !ok || task.EndedAt != nil || task.MainSessionID == "" || task.MainSessionID == s.ID {
		return
	}
	owner, owned, err := lookupMachineOwner(a.authn, s.MachineID)
	if err != nil || !owned || owner != task.Owner {
		return
	}
	if m, ok := a.registry.Get(s.MachineID); ok && a.containerSessions != nil && a.containerSessions.UsesManagedContainerChannel(ctx, owner, m.ID, m.ContainerID) {
		return
	}
	o := a.agentKeys.answer(owner)
	intent := "setup"
	if agentKeyCurrentTarget(o).BindingID != nil {
		intent = "replace"
	}
	machine, _, err := a.agentKeys.repo.Machine(ctx, s.MachineID)
	if err != nil {
		return
	}
	noticeKey := "dsh-key-missing:" + agentKeyHash([]any{s.ID, agentKeyCurrentTarget(o), machine.Epoch, machine.BootID})
	reply, err := a.agentKeys.RequestDecision(ctx, owner, "session:"+task.MainSessionID, "request", agentKeyRequest{
		Agent: "deepseek", Intent: intent, MachineID: s.MachineID, Reason: "key_missing", IdempotencyKey: noticeKey,
	})
	if err != nil {
		a.log.Warn("relay: member key decision unavailable", zap.String("session", s.ID), zap.Error(err))
		return
	}
	if reply.DecisionID == "" {
		return
	}
	s.DispatchedBySession = task.MainSessionID
	if err = a.storeLoopEvent(owner, sessiontools.EventSessionNotice, &s, reply.DecisionID, "", map[string]any{
		"reason": "key_missing", "decisionId": reply.DecisionID, "kind": "agent_key.fill",
	}, noticeKey); err != nil {
		a.log.Warn("relay: member key notice unavailable", zap.String("session", s.ID), zap.Error(err))
	}
}
