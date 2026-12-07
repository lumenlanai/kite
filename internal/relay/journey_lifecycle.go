package relay

import (
	"context"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/journey"
)

func (a *App) observeJourney(kind, user, machine, session, attempt, status, reason string) {
	if a.journey == nil || !journey.ValidID(user) {
		return
	}
	if !journey.ValidID(machine) {
		machine = ""
	}
	if !journey.ValidID(session) {
		session = ""
	}
	if !journey.ValidID(attempt) {
		attempt = ""
	}
	event := journey.Event{ID: uuid.NewString(), Schema: 1, Kind: kind, Source: "relay", OccurredAt: time.Now().UTC(), UserID: user, MachineID: machine, SessionID: session, AttemptID: attempt, Status: status, Reason: a.journeyFailureReason(reason)}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := a.journey.Record(ctx, event); err != nil {
		a.log.Warn("journey lifecycle storage failed", zap.String("kind", kind), zap.Error(err))
	}
}
func (a *App) journeyFailureReason(code string) string {
	switch code {
	case "machine_offline", "route_unavailable":
		return "offline"
	case "machine_upgrading":
		return "unavailable"
	case "agent_not_allowed", "cross_tenant":
		return "scope_denied"
	case "unsupported_agent":
		return "unsupported_agent"
	case "op_password_required", "permission_denied":
		return "permission_denied"
	case "max_concurrent", "concurrent_limit":
		return "concurrent_limit"
	case "start_cooldown":
		return "cooldown"
	default:
		if a.journey != nil {
			return a.journey.vocabulary.Reason(code)
		}
		return journey.KnownReason(code)
	}
}
