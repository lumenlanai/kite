package daemon

import (
	"encoding/json"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

// Parse native structured records only. Context counters are not spent tokens.
// Codex total_token_usage includes cached input; Usage stores disjoint buckets.
func codexNativeUsage(line []byte, sid, native string) (wire.SessionUsage, bool) {
	var v struct {
		Type    string    `json:"type"`
		At      time.Time `json:"timestamp"`
		Payload struct {
			Type string `json:"type"`
			Info *struct {
				Total *struct {
					Input  int64 `json:"input_tokens"`
					Output int64 `json:"output_tokens"`
					Cached int64 `json:"cached_input_tokens"`
				} `json:"total_token_usage"`
			} `json:"info"`
		} `json:"payload"`
	}
	if native == "" || json.Unmarshal(line, &v) != nil || v.Type != "event_msg" || v.Payload.Type != "token_count" || v.Payload.Info == nil || v.Payload.Info.Total == nil || v.At.IsZero() {
		return wire.SessionUsage{}, false
	}
	n := v.Payload.Info.Total
	if n.Input < 0 || n.Output < 0 || n.Cached < 0 || n.Cached > n.Input {
		return wire.SessionUsage{}, false
	}
	return wire.SessionUsage{SessionID: sid, NativeSessionID: native, EventID: "total", Kind: "cumulative", Source: "codex.rollout", Usage: &wire.Usage{InputTokens: n.Input - n.Cached, OutputTokens: n.Output, CacheReadTokens: n.Cached}, At: v.At}, true
}

func claudeNativeUsage(line []byte, sid, native string, since time.Time) (wire.SessionUsage, bool) {
	var v struct {
		Type    string    `json:"type"`
		At      time.Time `json:"timestamp"`
		Session string    `json:"sessionId"`
		Message struct {
			ID    string `json:"id"`
			Model string `json:"model"`
			Usage *struct {
				Input  int64 `json:"input_tokens"`
				Output int64 `json:"output_tokens"`
				Read   int64 `json:"cache_read_input_tokens"`
				Create int64 `json:"cache_creation_input_tokens"`
			} `json:"usage"`
		} `json:"message"`
	}
	if native == "" || json.Unmarshal(line, &v) != nil || v.Type != "assistant" || v.Session != native || v.Message.ID == "" || v.Message.Usage == nil || v.At.IsZero() || v.At.Before(since) {
		return wire.SessionUsage{}, false
	}
	n := v.Message.Usage
	if n.Input < 0 || n.Output < 0 || n.Read < 0 || n.Create < 0 {
		return wire.SessionUsage{}, false
	}
	return wire.SessionUsage{SessionID: sid, NativeSessionID: native, EventID: v.Message.ID, Kind: "message", Source: "claude.transcript", Model: v.Message.Model, Usage: &wire.Usage{InputTokens: n.Input, OutputTokens: n.Output, CacheReadTokens: n.Read, CacheCreationTokens: n.Create}, At: v.At}, true
}

func (p *ProcSupervisor) emitNativeUsage(v wire.SessionUsage) bool {
	ok := p.emitNativeUsageCursor(v, nil)
	if !ok {
		p.nativeTelemetryFailures.Add(1)
		if p.log != nil {
			p.log.Warn("daemon: best-effort native usage dropped", zap.String("kind", v.Kind))
		}
	}
	return ok
}

func (l *RelayLink) ackModeForEvent(typ wire.Type, mode int32) int32 {
	if typ == wire.TypeDaemonRestartResult {
		if l.restartReceiptsAck.Load() {
			return eventAckModeReliable
		}
		return eventAckModeUnknown
	}
	if typ == wire.TypeSessionReady && !l.sessionReadyAck.Load() || typ == wire.TypeSessionUsage && !l.usageAck.Load() || typ == wire.TypeSessionRuntimeOptions && !l.runtimeOptionsAck.Load() ||
		(typ == wire.TypeSessionEffortState || typ == wire.TypeSessionMCPState) && !l.pluginStateAck.Load() {
		return eventAckModeLegacy
	}
	return mode
}

func (l *RelayLink) nativeTelemetryFailureCount() uint64 {
	if l.sup == nil {
		return 0
	}
	return l.sup.nativeTelemetryFailures.Load()
}
