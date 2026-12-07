package relay

import (
	"context"
	"os"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/lib/configenv"
	"github.com/lumenlanai/kite/wire"
)

// Action usage accounting (per-lane token/cost totals for the action retro) is
// switched off by default. While off, session.usage is acknowledged and dropped:
// no inbox row, no task read, no work-record write, no telemetry budget charge.
// The retro then reports usage as not reported. Only the context-pressure notice
// to the action host stays live, served from a short-lived in-memory task cache.
//
// KITE_RELAY_ACTION_USAGE_TELEMETRY=on restores the original durable path.
const actionUsageTelemetryEnv = "KITE_RELAY_ACTION_USAGE_TELEMETRY"

const (
	actionContextPressureTokens = 400000
)

func actionUsageTelemetryFromEnv() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(actionUsageTelemetryEnv))) {
	case "on", "enabled":
		return true
	case "off", "disabled":
		return false
	}
	return configenv.Bool(actionUsageTelemetryEnv, false)
}

// actionUsageTelemetryEnabled is the single decision point for every usage path:
// reliable ingress, stored inbox rows, live telemetry frames and ACP turn.done.
func (a *App) actionUsageTelemetryEnabled() bool {
	return a.cfg != nil && a.cfg.ActionUsageTelemetry && !a.cfg.Inf.ActionUsageSummary
}

// acceptUsageWithoutTelemetry is the reliable-ingress path while accounting is
// off. The envelope is validated exactly as for durable admission; then the
// frame is ACKed so the daemon drops it from its outbox, and nothing is stored.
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
			return a.enqueueTerminalEventAck(conn, frame.DeliveryID, false,
				"session belongs to another machine identity")
		}
		a.noteUsageContextPressure(sess, event)
	}
	return a.enqueueTerminalEventAck(conn, frame.DeliveryID, true, "")
}

// applyStoredUsageWithoutTelemetry settles session.usage rows that older
// releases (or replays before the switch) left in the inbox. They are applied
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

// observeUsageWithoutTelemetry is the best-effort live-frame path while off.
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
