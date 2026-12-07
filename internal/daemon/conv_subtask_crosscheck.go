package daemon

import (
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

// Stop-hook background work is diagnostic only. Native conversation records
// remain authoritative; a hook cannot revive a terminal child or create one.
func (p *ProcSupervisor) checkSubtaskBackground(sessionID string, tasks []wire.BackgroundTask) {
	running := false
	for _, task := range tasks {
		if (task.Type == "agent" || task.Type == "local_agent") && task.Status == "running" {
			running = true
			break
		}
	}
	if !running {
		return
	}
	p.mu.Lock()
	s, ok := p.sessions[sessionID].(*ptySession)
	p.mu.Unlock()
	if !ok || carrierExact(s.convVendor) != carrierClaudeTx || s.convProj == nil {
		return
	}
	summary := s.convProj.Subtasks()
	if summary.Running == 0 && summary.Done+summary.Failed+summary.Stopped > 0 && p.log != nil {
		p.log.Warn("Stop hook reports running subtask after native records ended all children", zap.String("session", sessionID))
	}
}
