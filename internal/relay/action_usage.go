package relay

import (
	"context"
	"math"
	"strings"
	"sync"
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
	// Models 是按模型分开的累计；FirstAt / LastAt 是这条原生会话用量的起止（汇总按时间段取数用）。
	Models  []wire.UsageModelTotal `json:"models,omitempty"`
	FirstAt time.Time              `json:"firstAt,omitzero"`
	LastAt  time.Time              `json:"lastAt,omitzero"`
}

type actionCarrierFact struct {
	Resumed   *bool  `json:"resumed,omitempty"`
	LaneKey   string `json:"laneKey,omitempty"`
	SessionID string `json:"sessionId"`
	Agent     string `json:"agent"`
	Vendor    string `json:"vendor,omitempty"`
	Model     string `json:"model,omitempty"`
	// Provider / ModelLabel 是随键存下的快照：目录里一时查不到这个键时，读出显示用它兜底。
	Provider   string    `json:"provider,omitempty"`
	ModelLabel string    `json:"modelLabel,omitempty"`
	Effort     string    `json:"effort,omitempty"`
	Tier       string    `json:"tier,omitempty"` // 承载档位（会话开始时定下的派活档）
	MachineID  string    `json:"machineId"`
	At         time.Time `json:"at"`
	Kind       string    `json:"kind"`
}

func validNativeUsage(v wire.SessionUsage) bool {
	if v.SessionID == "" || len(v.SessionID) > 160 || v.NativeSessionID == "" || len(v.NativeSessionID) > 160 || v.EventID == "" || len(v.EventID) > 200 || len(v.Model) > 80 || len(v.Effort) > 40 || v.At.IsZero() || v.At.After(time.Now().Add(5*time.Minute)) {
		return false
	}
	switch v.Source {
	case "codex.rollout", "claude.transcript", "claude.statusline", "native.context", "daemon.turn", wire.UsageSourceDSHProjCache, wire.UsageSourceOpenCodePlugin:
	default:
		return false
	}
	switch v.Kind {
	case "message", "cumulative":
		if v.Usage == nil {
			return false
		}
		for _, n := range []int64{v.Usage.InputTokens, v.Usage.OutputTokens, v.Usage.CacheReadTokens, v.Usage.CacheCreationTokens, v.Usage.ReasoningTokens} {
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
	// codex 现按调用记（message）；更早的 daemon 仍发累计（cumulative）。
	return v.Kind == "message" && (v.Source == "claude.transcript" || v.Source == "daemon.turn" || v.Source == "codex.rollout" || v.Source == wire.UsageSourceOpenCodePlugin) ||
		v.Kind == "cumulative" && (v.Source == "codex.rollout" || v.Source == wire.UsageSourceDSHProjCache) || v.Kind == "cost" && v.Source == "claude.statusline" || v.Kind == "context" && v.Source == "native.context"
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
	fact := actionCarrierFact{LaneKey: s.TaskLane, SessionID: s.ID, Agent: s.Agent, Vendor: s.Vendor, Model: s.Model, Effort: s.Effort, Tier: sessionTier(s), MachineID: s.MachineID, Kind: kind, At: at}
	if provider, label, found := a.modelSnapshot(ctx, t.Owner, s.MachineID, s.Agent, s.Model); found {
		fact.Provider, fact.ModelLabel = provider, label
	}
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
			// 旧 daemon 的模型是原生写法：在收帧处一次性换成键，之后只见到键。
			if ev.Model != "" && !a.daemonModelKeyCap(machineID) {
				ev.Model = usageBucketKeyUS(sessionModelVendor(sess), ev.Model)
			}
			a.observeUsageWithoutTelemetry(sess, ev)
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
		if a.applyMCPState(ev.SessionID, ev.ToolsAttached, sanitizeMCPState(ev.MCP)) {
			a.broadcastFleet()
		}
	}
}

// applyMCPState 记下会话的云鸢工具连接状态。行动成员的工具没接上时告诉主持一声，
// 之后接上了再说一声「已就绪」，主持据此决定什么时候让它交回结果。
func (a *App) applyMCPState(sessionID string, toolsAttached *bool, mcp map[string]string) bool {
	return a.applyToolsState(sessionID, toolsAttached, mcp, false)
}

// applyToolsState 同 applyMCPState；unavailable 表示这次运行里工具不会再接上（启动参数被拒、
// 连接不上），提醒换成对应的说法。
func (a *App) applyToolsState(sessionID string, toolsAttached *bool, mcp map[string]string, unavailable bool) bool {
	before, _ := a.sessions.Get(sessionID)
	if !a.sessions.SetMCPState(sessionID, toolsAttached, mcp) {
		return false
	}
	session, ok := a.sessions.Get(sessionID)
	if !ok || toolsAttached == nil || session.ActionRole != wire.ActionRoleWorker {
		return true
	}
	key, reason := "action.member.tools_not_ready", "tools_not_ready"
	if unavailable {
		key, reason = "action.member.tools_unavailable", "tools_unavailable"
	}
	if *toolsAttached {
		if before.ToolsAttached == nil || *before.ToolsAttached {
			return true
		}
		key, reason = "action.member.tools_ready", "tools_ready"
	}
	if !a.toolNotices.enqueue(func() {
		loc := a.agentLocaleOf(a.memberRecipient(nil, session))
		a.emitLoopEvent(a.loopOwnerOf(session), sessiontools.EventSessionNotice, &session, "", "",
			map[string]any{"reason": reason, "text": agenttext.T(loc, key, nil)},
			"kite-tools-"+reason+":"+session.ID+":"+session.RunID)
	}) && a.log != nil {
		a.log.Warn("relay: member tool notice queue full, notice dropped", zap.String("session", session.ID), zap.String("reason", reason))
	}
	return true
}

// toolNoticeQueue 在后台按到达顺序写成员工具状态提醒。写提醒要查收件人、写事件存储，
// 不能占着 daemon 的入站锁、hello 对账或读循环（一次 hello 重报可能带好几条）。
type toolNoticeQueue struct {
	mu      sync.Mutex
	pending []func()
	running bool
}

const toolNoticeQueueLimit = 1024

func (q *toolNoticeQueue) enqueue(write func()) bool {
	q.mu.Lock()
	if len(q.pending) >= toolNoticeQueueLimit {
		q.mu.Unlock()
		return false
	}
	q.pending = append(q.pending, write)
	if q.running {
		q.mu.Unlock()
		return true
	}
	q.running = true
	q.mu.Unlock()
	go q.drain()
	return true
}

func (q *toolNoticeQueue) drain() {
	for {
		q.mu.Lock()
		if len(q.pending) == 0 {
			q.running = false
			q.mu.Unlock()
			return
		}
		write := q.pending[0]
		q.pending[0] = nil
		q.pending = q.pending[1:]
		q.mu.Unlock()
		write()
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

func sessionTier(s Session) string {
	if s.RuntimeOptions == nil {
		return ""
	}
	return s.RuntimeOptions.Tier
}
