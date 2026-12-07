package relay

import "time"

func (r *Registry) SetDaemonStartedAt(id, started string, resumable []string) {
	if _, err := time.Parse(time.RFC3339Nano, started); err != nil {
		started = ""
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if m, ok := r.machines[id]; ok {
		m.DaemonStartedAt = started
		m.RestartResumableSessions = append([]string(nil), resumable...)
	}
}
func (h *Hub) DaemonSupportsRestartPlan(id string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	c, ok := h.daemons[id]
	if !ok {
		return false
	}
	c.restartMu.Lock()
	defer c.restartMu.Unlock()
	return c.restartPlanCap && !c.restartReconciling
}
