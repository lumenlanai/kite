package daemon

import "github.com/lumenlanai/kite/wire"

func (p *ProcSupervisor) reportSessionUnapplied(sessionID string, detail wire.UnappliedDetail) bool {
	f, err := wire.NewFrame(wire.TypeSessionUnapplied, wire.SessionUnapplied{
		SessionID:        sessionID,
		UnappliedOptions: []string{detail.Code},
		UnappliedDetails: []wire.UnappliedDetail{detail},
	})
	if err != nil || p.emit == nil {
		return false
	}
	p.emit(f)
	return true
}
