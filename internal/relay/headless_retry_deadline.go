package relay

import "time"

func (r *headlessLeadRouter) runtimeRetryDeadline(id string, deadline time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if entry := r.pending[id]; entry != nil {
		entry.call.Deadline = deadline
	}
}
