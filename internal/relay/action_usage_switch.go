package relay

import (
	"context"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

const actionContextPressureTokens = 400000

// acceptUsageWithoutTelemetry validates and ACKs legacy reliable usage on inbox
// adapters without watermarks so daemons can drop it from their outbox.
func (a *App) acceptUsageWithoutTelemetry(machineID string, conn *wsConn, frame wire.Frame) bool {
	if _, err := newTerminalInboxEvent(machineID, frame, time.Now()); err != nil {
		a.metrics.terminalInboxEvents.WithLabelValues("conflict").Inc()
		a.log.Warn("relay: 拒绝非法 reliable terminal frame，断开且不 ACK",
			zap.String("machine", machineID), zap.String("type", string(frame.Type)), zap.Error(err))
		return false
	}
	var event wire.SessionUsage
	_ = frame.Decode(&event) // newTerminalInboxEvent already proved it decodes.
	a.metrics.actionUsageDropped.WithLabelValues("ingress").Inc()
	if sess, ok := a.sessions.Get(event.SessionID); ok {
		if sess.MachineID != machineID {
			return a.enqueueTerminalEventAck(machineID, conn, frame.DeliveryID, false,
				"session belongs to another machine identity")
		}
		a.noteUsageContextPressure(sess, event)
	}
	return a.enqueueTerminalEventAck(machineID, conn, frame.DeliveryID, true, "")
}

// applyStoredUsageWithoutTelemetry settles session.usage rows that older
// releases left in the inbox. They are applied
// as dropped and never wait for their session, so later events are not blocked.
func (a *App) applyStoredUsageWithoutTelemetry(inbox TerminalInboxEvent) error {
	var event wire.SessionUsage
	if err := inbox.Frame.Decode(&event); err != nil {
		return terminalInboxPermanent("invalid usage snapshot: %v", err)
	}
	a.metrics.actionUsageDropped.WithLabelValues("inbox").Inc()
	if sess, ok := a.sessions.Get(event.SessionID); ok && sess.MachineID == inbox.MachineID {
		a.noteUsageContextPressure(sess, event)
	}
	return nil
}

// observeUsageWithoutTelemetry handles best-effort legacy usage frames.
func (a *App) observeUsageWithoutTelemetry(sess Session, event wire.SessionUsage) {
	a.metrics.actionUsageDropped.WithLabelValues("live").Inc()
	a.noteUsageContextPressure(sess, event)
}

// noteUsageContextPressure keeps the host notice real time without recording
// usage. Only over-threshold context snapshots look up the task, through the
// cache; the notice keeps its durable dedupe key.
func (a *App) noteUsageContextPressure(sess Session, event wire.SessionUsage) {
	if event.Kind != "context" || event.ContextUsed <= actionContextPressureTokens || sess.TaskID == "" ||
		a.tasks == nil || !validNativeUsage(event) || event.SessionID != sess.ID {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()
	task, ok, err := a.TaskEntity().Get(ctx, sess.TaskID)
	if err != nil {
		a.noteActionTelemetryFailure(err)
		return
	}
	if !ok || !task.hasCodename() || event.At.Before(task.CreatedAt) ||
		task.EndedAt != nil && event.At.After(*task.EndedAt) {
		return
	}
	a.noteActionTelemetryFailure(a.notifyContextPressure(task, sess, event))
}
