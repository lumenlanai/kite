package relay

import (
	"context"
	"math"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/kit/digest"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

type actionUsageFact struct {
	Truncated    bool              `json:"truncated"`
	MessageCount int               `json:"messageCount"`
	SessionID    string            `json:"sessionId"`
	MachineID    string            `json:"machineId"`
	Agent        string            `json:"agent"`
	Vendor       string            `json:"vendor,omitempty"`
	LaneKey      string            `json:"laneKey,omitempty"`
	Scope        string            `json:"scope"`
	Event        wire.SessionUsage `json:"event"`
}

type actionCarrierFact struct {
	Resumed   *bool     `json:"resumed,omitempty"`
	LaneKey   string    `json:"laneKey,omitempty"`
	SessionID string    `json:"sessionId"`
	Agent     string    `json:"agent"`
	Vendor    string    `json:"vendor,omitempty"`
	Model     string    `json:"model,omitempty"`
	Effort    string    `json:"effort,omitempty"`
	MachineID string    `json:"machineId"`
	At        time.Time `json:"at"`
	Kind      string    `json:"kind"`
}

func validNativeUsage(v wire.SessionUsage) bool {
	if v.SessionID == "" || len(v.SessionID) > 160 || v.NativeSessionID == "" || len(v.NativeSessionID) > 160 || v.EventID == "" || len(v.EventID) > 200 || len(v.Model) > 80 || len(v.Effort) > 40 || v.At.IsZero() || v.At.After(time.Now().Add(5*time.Minute)) {
		return false
	}
	switch v.Source {
	case "codex.rollout", "claude.transcript", "claude.statusline", "native.context", "daemon.turn":
	default:
		return false
	}
	switch v.Kind {
	case "message", "cumulative":
		if v.Usage == nil {
			return false
		}
		for _, n := range []int64{v.Usage.InputTokens, v.Usage.OutputTokens, v.Usage.CacheReadTokens, v.Usage.CacheCreationTokens} {
			if n < 0 || n > 1e15 {
				return false
			}
		}
	case "cost":
		if v.EstimatedUSD == nil || math.IsNaN(*v.EstimatedUSD) || math.IsInf(*v.EstimatedUSD, 0) || *v.EstimatedUSD < 0 || *v.EstimatedUSD > 1e9 {
			return false
		}
	case "context":
		if v.ContextUsed < 0 || v.ContextWindow <= 0 || v.ContextUsed > 1e9 || v.ContextWindow > 1e9 {
			return false
		}
	default:
		return false
	}
	// A source has one counter model; arbitrary mixtures cannot be double counted.
	return v.Kind == "message" && (v.Source == "claude.transcript" || v.Source == "daemon.turn") || v.Kind == "cumulative" && v.Source == "codex.rollout" || v.Kind == "cost" && v.Source == "claude.statusline" || v.Kind == "context" && v.Source == "native.context"
}

// Merge into one bounded native-session aggregate; workflow locks/journals are
// deliberately excluded. Telemetry errors are handled by each best-effort caller.
func (a *App) recordNativeUsage(ctx context.Context, s Session, v wire.SessionUsage) error {
	budget := a.nativeUsageWriteTimeout
	if budget <= 0 {
		budget = 250 * time.Millisecond
	}
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	if !validNativeUsage(v) || v.SessionID != s.ID {
		return errInvalidArguments
	}
	if s.TaskID == "" {
		return nil
	}
	t, ok, err := a.tasks.GetTask(ctx, s.TaskID)
	if err != nil {
		return err
	}
	if !ok || !t.hasCodename() {
		return nil
	}
	if v.At.Before(t.CreatedAt) || t.EndedAt != nil && v.At.After(*t.EndedAt) {
		return nil
	}
	scope := "observed_native_messages"
	if v.Kind == "cumulative" || v.Kind == "cost" {
		scope = "native_session_lifetime"
	}
	f := actionUsageFact{SessionID: s.ID, MachineID: s.MachineID, Agent: s.Agent, Vendor: s.Vendor, LaneKey: s.TaskLane, Scope: scope, Event: v}
	id := "u_" + digest.JSON([]string{s.MachineID, v.NativeSessionID})[:40]
	_, err = a.dossier.UpdateActionTelemetry(ctx, ActionTelemetryWrite{Owner: t.Owner, TaskID: t.ID, Kind: "usage", ID: id, Usage: &f, Now: time.Now()})
	if err != nil {
		return err
	}
	return a.notifyContextPressure(t, s, v)
}

func (a *App) notifyContextPressure(t AgentTask, s Session, v wire.SessionUsage) error {
	if v.Kind != "context" || v.ContextUsed <= actionContextPressureTokens || t.EndedAt != nil || t.MainSessionID == "" {
		return nil
	}
	// Route to the current host, including after host replacement. A durable event
	// dedupe key survives retries; this is an automatic notice, never a user message.
	s.DispatchedBySession = t.MainSessionID
	loc := a.agentLocaleOf(t.MainSessionID)
	notice := agenttext.T(loc, "notice.context_pressure", agenttext.P{
		"prefix": autoNoticePrefix(loc),
		"text":   agenttext.T(loc, "notice.context_pressure_text", nil),
	})
	return a.storeLoopEvent(t.Owner, sessiontools.EventSessionNotice, &s, "", "", map[string]any{"text": notice, "reason": "context_pressure", "used": v.ContextUsed, "window": v.ContextWindow}, "action_context:"+t.ID+":"+s.ID)
}

func (a *App) recordActionCarrier(ctx context.Context, s Session, kind, key string, at time.Time, resumed ...*bool) error {
	ctx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
	defer cancel()
	if s.TaskID == "" {
		return nil
	}
	t, ok, err := a.tasks.GetTask(ctx, s.TaskID)
	if err != nil {
		return err
	}
	if !ok || !t.hasCodename() || t.EndedAt != nil {
		return nil
	}
	if at.IsZero() {
		at = time.Now().UTC()
	}
	s = applySessionModelView(s)
	fact := actionCarrierFact{LaneKey: s.TaskLane, SessionID: s.ID, Agent: s.Agent, Vendor: s.Vendor, Model: s.Model, Effort: s.Effort, MachineID: s.MachineID, Kind: kind, At: at}
	if len(resumed) > 0 {
		fact.Resumed = resumed[0]
	}
	_, err = a.dossier.UpdateActionTelemetry(ctx, ActionTelemetryWrite{Owner: t.Owner, TaskID: t.ID, Kind: "session_start", ID: "s_" + digest.JSON(s.ID)[:40], Key: key, Carrier: &fact, Now: at})
	return err
}

func (a *App) handleSessionTelemetry(machineID string, f wire.Frame) {
	switch f.Type {
	case wire.TypeSessionSyncState:
		var ev wire.SessionSyncState
		if f.Decode(&ev) != nil {
			return
		}
		if _, ok := a.daemonSessionForEvent(machineID, ev.SessionID, wire.TypeSessionSyncState); !ok {
			return
		}
		if a.sessions.SetSyncState(ev.SessionID, ev.State, ev.ObservedAtMs) {
			a.broadcastFleet()
		}
	case wire.TypeSessionUsage:
		var ev wire.SessionUsage
		if f.Decode(&ev) != nil || !validNativeUsage(ev) {
			return
		}
		if sess, ok := a.daemonSessionForEvent(machineID, ev.SessionID, wire.TypeSessionUsage); ok {
			if !a.actionUsageTelemetryEnabled() {
				a.observeUsageWithoutTelemetry(sess, ev)
				return
			}
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			if err := a.recordNativeUsage(ctx, sess, ev); err != nil {
				a.noteActionTelemetryFailure(err)
			}
		}
	case wire.TypeSessionContext:
		// 上下文用量：记在会话上，用户看得出的变化才广播一次机群快照（主对话的「上下文 82%」）。
		var ev wire.SessionContext
		if f.Decode(&ev) != nil || ev.Window <= 0 || ev.Used < 0 {
			return
		}
		if _, ok := a.daemonSessionForEvent(machineID, ev.SessionID, wire.TypeSessionContext); !ok {
			return
		}
		if a.sessions.SetContext(ev.SessionID, ev.Used, ev.Window, time.Now()) {
			a.broadcastFleet()
		}

	case wire.TypeSessionRuntimeOptions:
		a.handleRuntimeOptions(machineID, f)

	case wire.TypeSessionEffortState:
		var ev wire.SessionEffortState
		if f.Decode(&ev) != nil || (ev.State != "requested" && ev.State != "confirmed" && ev.State != "rejected") {
			return
		}
		if ev.Effective != "" && !wire.EffortValueValid(ev.Effective) {
			ev.Effective = "" // 不合法按「读不到」处理，不拿它当实际档位。
		}
		if _, ok := a.daemonSessionForEvent(machineID, ev.SessionID, wire.TypeSessionEffortState); !ok {
			return
		}
		if a.sessions.SetEffortState(ev.SessionID, ev.State, ev.Effective) {
			a.broadcastFleet()
		}

	case wire.TypeSessionMCPState:
		var ev wire.SessionMCPState
		if f.Decode(&ev) != nil {
			return
		}
		if _, ok := a.daemonSessionForEvent(machineID, ev.SessionID, wire.TypeSessionMCPState); !ok {
			return
		}
		if a.sessions.SetMCPState(ev.SessionID, ev.ToolsAttached, sanitizeMCPState(ev.MCP)) {
			a.broadcastFleet()
		}
	}
}

// sanitizeMCPState 收口插件读回的名字与状态词：它们来自用户机器上的插件，长度与字符都不该无界。
func sanitizeMCPState(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for name, state := range in {
		name = strings.TrimSpace(name)
		state = strings.TrimSpace(state)
		if name == "" || len(name) > 64 || state == "" || len(state) > 24 {
			continue
		}
		out[name] = state
		if len(out) >= 32 {
			break
		}
	}
	return out
}

func (a *App) noteLegacyActionCarrier(ev wire.SessionStarted) {
	if sess, ok := a.sessions.Get(ev.SessionID); ok {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		if err := a.recordActionCarrier(ctx, sess, "started", digest.JSON(ev), time.Now().UTC(), ev.Resumed); err != nil {
			a.noteActionTelemetryFailure(err)
		}
		cancel()
	}
}

func (a *App) noteActionTelemetryFailure(err error) {
	if err == nil {
		return
	}
	Metrics().actionTelemetryFailures.Inc()
	a.log.Warn("relay: best-effort action telemetry dropped", zap.Error(err))
}
