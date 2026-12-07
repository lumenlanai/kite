package relay

import (
	"context"
	"errors"
	"strings"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

// J15 seam: PH owns run validation and the atomic/idempotent lifecycle effect,
// including history and broadcast. The caller already holds the session lifecycle
// lock and has authenticated the machine. The batch integrator supplies the adapter;
// this branch does not call an unmerged PH implementation or write a second phase.
type arbiterTurnLifecycle interface {
	ApplyTurnStarted(context.Context, Session, TerminalInboxEvent, wire.TurnStarted) error
}

func turnArbiterEventSessionID(frame wire.Frame) (string, error) {
	var started wire.TurnStarted
	if err := frame.Decode(&started); err != nil {
		return "", err
	}
	if started.SessionID == "" || strings.TrimSpace(started.SessionID) != started.SessionID || started.Generation == "" {
		return "", errors.New("invalid turn.started identity")
	}
	return started.SessionID, nil
}

func (a *App) handleLegacyArbiterTurnStarted(machineID string, frame wire.Frame) {
	if err := a.applyArbiterTurnStarted(context.Background(), TerminalInboxEvent{MachineID: machineID, Frame: frame}); err != nil {
		a.log.Warn("native turn start rejected", zap.Error(err))
	}
}

// Input-bound starts already exist in relay history. Only the arbiter's native
// d: starts add a new boundary; replay cannot create another turn or broadcast.
// PH owns run validation and the phase transition at this ingress.
func (a *App) applyArbiterTurnStarted(ctx context.Context, inbox TerminalInboxEvent) error {
	var event wire.TurnStarted
	if err := inbox.Frame.Decode(&event); err != nil {
		return err
	}
	unlock := a.lockSessionLifecycle(event.SessionID)
	defer unlock()
	sess, ok := a.daemonSessionForEvent(inbox.MachineID, event.SessionID, wire.TypeTurnStarted)
	if !ok {
		return terminalInboxPermanent("turn.started session is unknown or belongs to another machine")
	}
	if strings.HasPrefix(event.Generation, wire.DaemonGenerationPrefix) && !wire.ValidateDaemonGeneration(event.Generation, event.SessionID) {
		return terminalInboxPermanent("invalid daemon turn generation")
	}
	return a.arbiterTurnLifecycle.ApplyTurnStarted(ctx, sess, inbox, event)
}
