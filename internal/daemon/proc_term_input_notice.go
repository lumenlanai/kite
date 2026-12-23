package daemon

import (
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

// 无 requestId 的输入（单键、鼠标）没送到时的告知间隔：同一会话同一原因最多一条。
const inputNoticeInterval = 5 * time.Second

// emitLimitedInputResult 回一条无 requestId 的 term.input.result(failed)：不是会话错误，不落库，不广播，
// relay 只把它送给最近敲键的那条网页连接。
func (p *ProcSupervisor) emitLimitedInputResult(sessionID, reason string) {
	now := time.Now()
	key := sessionID + "\x00" + reason
	p.inputNoticeMu.Lock()
	if last, ok := p.inputNoticeAt[key]; ok && now.Sub(last) < inputNoticeInterval {
		p.inputNoticeMu.Unlock()
		return
	}
	if p.inputNoticeAt == nil {
		p.inputNoticeAt = make(map[string]time.Time)
	}
	for k, at := range p.inputNoticeAt {
		if now.Sub(at) >= inputNoticeInterval {
			delete(p.inputNoticeAt, k)
		}
	}
	p.inputNoticeAt[key] = now
	p.inputNoticeMu.Unlock()
	if p.log != nil {
		p.log.Warn("term.input.notice", zap.String("session", sessionID), zap.String("reason", reason))
	}
	if f, err := wire.NewFrame(wire.TypeTermInputResult, wire.TermInputResult{SessionID: sessionID, Result: "failed", Reason: reason}); err == nil {
		p.emit(f)
	}
}
