package daemon

import (
	"errors"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

// openNativeCodexTurn 是 codex 协议路径的原生开轮：turn/started 没有对应的 daemon 送达时（终端里打字、
// codex 排队自己开的下一轮）按 turnId 开一轮；relay 已开的那一轮由仲裁器吸收。
func (p *ProcSupervisor) openNativeCodexTurn(sessionID, turnID string) {
	p.mu.Lock()
	sess, meta := p.sessions[sessionID], p.sessMeta[sessionID]
	_, tui := sess.(termSession)
	p.mu.Unlock()
	if !tui || meta.kind == wire.SessionKindShell || carrierFor(meta.vendor) != carrierCodexProto {
		return
	}
	a := p.sessionTurnArbiter(sessionID, "codex")
	_, opened, err := a.OpenNativeTurn(a.currentRun(), turnID)
	result := "already_open"
	switch {
	case err != nil:
		result = "error"
		if errors.Is(err, errArbiterHeldForUpgrade) {
			result = "held"
		}
	case opened:
		result = "opened"
	}
	nativeTurnOpens.WithLabelValues("codex", codexAppServerSource, result).Inc()
	if err != nil && p.log != nil {
		p.log.Warn("native turn opening failed", zap.String("source", codexAppServerSource), zap.Error(err))
	}
}
