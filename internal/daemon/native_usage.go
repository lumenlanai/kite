package daemon

import (
	"bytes"
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/internal/usageagg"
	"github.com/lumenlanai/kite/wire"
)

// Parse native structured records only. Context counters are not spent tokens.
//
// codex 每次模型调用后写一条 token_count：last_token_usage 是这一次调用的用量，total_token_usage 是整条
// 原生会话的累计。按调用记账（kind=message），事件号取累计 total_tokens：同一次调用重复写出的 token_count
// 累计不变，自然去重；info 为空（只报额度）或累计为 0 的不算一次调用。input_tokens 含命中缓存的部分，
// 拆成互斥的桶；reasoning_output_tokens 已含在 output_tokens 里，只作说明。model 由调用方从最近一条
// turn_context 带入。
func codexNativeUsage(line []byte, sid, native, model string, since time.Time) (wire.SessionUsage, bool) {
	type counts struct {
		Input      int64 `json:"input_tokens"`
		Cached     int64 `json:"cached_input_tokens"`
		CacheWrite int64 `json:"cache_write_input_tokens"`
		Output     int64 `json:"output_tokens"`
		Reasoning  int64 `json:"reasoning_output_tokens"`
		Total      int64 `json:"total_tokens"`
	}
	var v struct {
		Type    string    `json:"type"`
		At      time.Time `json:"timestamp"`
		Payload struct {
			Type string `json:"type"`
			Info *struct {
				Total *counts `json:"total_token_usage"`
				Last  *counts `json:"last_token_usage"`
			} `json:"info"`
		} `json:"payload"`
	}
	if native == "" || !bytes.Contains(line, []byte(`"token_count"`)) || json.Unmarshal(line, &v) != nil || v.Type != "event_msg" || v.Payload.Type != "token_count" || v.Payload.Info == nil || v.Payload.Info.Total == nil || v.Payload.Info.Last == nil || v.At.IsZero() || v.At.Before(since) {
		return wire.SessionUsage{}, false
	}
	n, total := v.Payload.Info.Last, v.Payload.Info.Total
	if total.Total <= 0 || n.Input < 0 || n.Output < 0 || n.Cached < 0 || n.CacheWrite < 0 || n.Reasoning < 0 || n.Cached > n.Input || n.Reasoning > n.Output {
		return wire.SessionUsage{}, false
	}
	// OpenAI 对输入超过 272K 的调用整次按长上下文价计费（官方价目页，2026-12-18 核对），这种调用记在
	// 「模型@long」名下，价目表分开列价。
	if model != "" && n.Input > codexLongContextInput {
		model = usageagg.JoinBucket(model, usageagg.TierLong)
	}
	// 缓存写入按含在 input_tokens 里拆出；若某个版本没含进去，未命中输入不减它，不出负数。
	uncached := n.Input - n.Cached - n.CacheWrite
	if uncached < 0 {
		uncached = n.Input - n.Cached
	}
	return wire.SessionUsage{SessionID: sid, NativeSessionID: native, EventID: "tc:" + strconv.FormatInt(total.Total, 10), Kind: "message", Source: "codex.rollout", Model: model,
		Usage: &wire.Usage{InputTokens: uncached, OutputTokens: n.Output, CacheReadTokens: n.Cached, CacheCreationTokens: n.CacheWrite, ReasoningTokens: n.Reasoning}, At: v.At}, true
}

const codexLongContextInput = 272_000

// codexTurnModel 读 turn_context 里这一轮用的模型；后面的 token_count 都记在它名下。
func codexTurnModel(line []byte) (string, bool) {
	if !bytes.Contains(line, []byte(`"turn_context"`)) {
		return "", false
	}
	var v struct {
		Type    string `json:"type"`
		Payload struct {
			Model string `json:"model"`
		} `json:"payload"`
	}
	if json.Unmarshal(line, &v) != nil || v.Type != "turn_context" {
		return "", false
	}
	model := strings.TrimSpace(v.Payload.Model)
	if model == "" || len(model) > 80 {
		return "", false
	}
	return model, true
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
