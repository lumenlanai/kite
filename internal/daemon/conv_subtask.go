package daemon

import (
	"time"

	"github.com/lumenlanai/kite/wire"
)

// Intermediate count changes coalesce for two seconds. A terminal summary
// flushes immediately, before session.done, and cancels any old running summary.
func (s *ptySession) onConvSubtasks(summary wire.ConvSubtaskSummary) {
	s.convSubtaskMu.Lock()
	s.convSubtaskPending = &summary
	if summary.Running == 0 {
		s.convSubtaskGeneration++
		if s.convSubtaskTimer != nil {
			s.convSubtaskTimer.Stop()
			s.convSubtaskTimer = nil
		}
		s.convSubtaskPending = nil
		s.emitConvFrame(wire.TypeConvSubtasks, summary)
		s.convSubtaskMu.Unlock()
		return
	}
	if s.convSubtaskTimer == nil {
		s.convSubtaskGeneration++
		generation := s.convSubtaskGeneration
		// poll-ok: 主信号是 onConvSubtasks 的每次调用；定时器只把 2 秒内的连续更新合成一帧，不轮询状态。
		s.convSubtaskTimer = time.AfterFunc(2*time.Second, func() {
			s.convSubtaskMu.Lock()
			defer s.convSubtaskMu.Unlock()
			if generation != s.convSubtaskGeneration {
				return
			}
			pending := s.convSubtaskPending
			s.convSubtaskPending = nil
			s.convSubtaskTimer = nil
			if pending != nil {
				s.emitConvFrame(wire.TypeConvSubtasks, *pending)
			}
		})
	}
	s.convSubtaskMu.Unlock()
}

// A new relay socket needs a baseline even when counts did not change offline.
// Snapshot the sessions under the supervisor lock, then project and emit outside it.
func (p *ProcSupervisor) resendConvSubtasks() {
	if p == nil {
		return
	}
	p.mu.Lock()
	var sessions []*ptySession
	for _, session := range p.sessions {
		if s, ok := session.(*ptySession); ok && s.convProj != nil {
			sessions = append(sessions, s)
		}
	}
	p.mu.Unlock()
	for _, s := range sessions {
		s.onConvSubtasks(s.convProj.Subtasks())
	}
}
