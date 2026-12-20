package daemon

import (
	"encoding/json"
	"time"

	"github.com/google/uuid"

	"github.com/lumenlanai/kite/internal/convproj"
	"github.com/lumenlanai/kite/wire"
)

// waitSnapshot reads every projection window while holding the session lock,
// retaining only waits still owned by the running adapter.
func (s *acpSession) waitSnapshot() wire.SessionWaits {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := wire.SessionWaits{Items: []wire.ConvItem{}}
	req := wire.ConvSnapshotRequest{Limit: convproj.MaxSnapshotItems}
	for {
		snap := s.proj.Snapshot(req)
		out.SessionID, out.Epoch, out.Rev = s.id, snap.Epoch, snap.Rev
		for _, item := range snap.Items {
			w := s.waits[item.MenuID]
			if item.Kind != "waiting" || item.State != "open" || w == nil {
				continue
			}
			item.Permission = w.permission
			out.Items = append(out.Items, item)
		}
		if snap.OlderSeq == 0 || snap.OlderSeq == req.BeforeSeq {
			break
		}
		req.BeforeSeq = snap.OlderSeq
	}
	return out
}

func (s *acpSession) emitWaitSnapshot() {
	s.waitSnapshotSendMu.Lock()
	defer s.waitSnapshotSendMu.Unlock()
	parts, err := splitWaitSnapshot(s.waitSnapshot())
	if err != nil {
		return
	}
	for _, part := range parts {
		s.outFrame(wire.TypeSessionWaits, part)
	}
}

// Each fragment stays well below the relay's 4 MiB websocket read limit.
// The relay applies the set only after all fragments have arrived.
func splitWaitSnapshot(snapshot wire.SessionWaits) ([]wire.SessionWaits, error) {
	const budget = 1 << 20
	var groups [][]wire.ConvItem
	var group []wire.ConvItem
	size := 1024
	for _, item := range snapshot.Items {
		raw, err := json.Marshal(item)
		if err != nil {
			return nil, err
		}
		if len(group) > 0 && size+len(raw)+1 > budget {
			groups = append(groups, group)
			group = nil
			size = 1024
		}
		group = append(group, item)
		size += len(raw) + 1
	}
	groups = append(groups, group)
	if len(groups) == 1 {
		return []wire.SessionWaits{snapshot}, nil
	}
	id := uuid.NewString()
	parts := make([]wire.SessionWaits, len(groups))
	for i, items := range groups {
		parts[i] = wire.SessionWaits{SessionID: snapshot.SessionID, Epoch: snapshot.Epoch, Rev: snapshot.Rev, Items: items, SnapshotID: id, Part: i + 1, Parts: len(groups)}
	}
	return parts, nil
}

func (p *ProcSupervisor) waitSession(id string) *acpSession {
	p.mu.Lock()
	defer p.mu.Unlock()
	s, _ := p.sessions[id].(*acpSession)
	return s
}

func (l *RelayLink) resyncAllWaits() {
	if l.sup == nil {
		return
	}
	l.sup.mu.Lock()
	var ids []string
	for id, session := range l.sup.sessions {
		if _, ok := session.(*acpSession); ok {
			ids = append(ids, id)
		}
	}
	l.sup.mu.Unlock()
	for _, id := range ids {
		l.markWaitResync(id)
	}
}

func (l *RelayLink) noteDroppedWaitFrame(sf scannedFrame) {
	f := sf.frame
	var sid string
	switch f.Type {
	case wire.TypeConvEvent:
		var event wire.ConvDelta
		if f.Decode(&event) == nil {
			sid = event.SessionID
		}
	case wire.TypeConvSnapshot:
		var event wire.ConvSnapshot
		if f.Decode(&event) == nil {
			sid = event.SessionID
		}
	case wire.TypePermissionReq:
		var event wire.PermissionRequest
		if f.Decode(&event) == nil {
			sid = event.SessionID
		}
	case wire.TypeSessionWaits:
		var event wire.SessionWaits
		if f.Decode(&event) == nil {
			sid = event.SessionID
		}
	}
	if sid != "" {
		l.markWaitResync(sid)
	}
}

func (l *RelayLink) markWaitResync(sid string) {
	l.waitResyncMu.Lock()
	if l.waitResyncDirty == nil {
		l.waitResyncDirty = make(map[string]uint64)
	}
	l.waitResyncDirty[sid]++
	if !l.waitResyncRunning {
		l.waitResyncRunning = true
		go l.flushWaitResync()
	}
	l.waitResyncMu.Unlock()
}

func (l *RelayLink) flushWaitResync() {
	for {
		l.waitResyncMu.Lock()
		var sid string
		var generation uint64
		for sid, generation = range l.waitResyncDirty {
			break
		}
		if sid == "" {
			l.waitResyncRunning = false
			l.waitResyncMu.Unlock()
			return
		}
		l.waitResyncMu.Unlock()
		if l.sup == nil {
			l.waitResyncMu.Lock()
			l.waitResyncRunning = false
			l.waitResyncMu.Unlock()
			return
		}
		s := l.sup.waitSession(sid)
		status := 1
		if s != nil {
			s.waitSnapshotSendMu.Lock()
			parts, err := splitWaitSnapshot(s.waitSnapshot())
			if err != nil {
				status = 2
			} else {
				for _, part := range parts {
					f, err := wire.NewFrame(wire.TypeSessionWaits, part)
					if err != nil {
						status = 2
						break
					}
					for {
						status = l.enqueueOrdinaryJSON(f)
						if status != 2 {
							break
						}
						timer := time.NewTimer(100 * time.Millisecond)
						if l.ctx == nil {
							<-timer.C
						} else {
							select {
							case <-timer.C:
							case <-l.ctx.Done():
								timer.Stop()
								s.waitSnapshotSendMu.Unlock()
								l.waitResyncMu.Lock()
								l.waitResyncRunning = false
								l.waitResyncMu.Unlock()
								return
							}
						}
					}
					if status != 1 {
						break
					}
				}
			}
			s.waitSnapshotSendMu.Unlock()
		}
		if status == 0 {
			l.waitResyncMu.Lock()
			l.waitResyncRunning = false
			l.waitResyncMu.Unlock()
			return // reconnect republishes all live sessions
		}
		if status == 2 {
			timer := time.NewTimer(100 * time.Millisecond)
			if l.ctx == nil {
				<-timer.C
			} else {
				select {
				case <-timer.C:
				case <-l.ctx.Done():
					timer.Stop()
					l.waitResyncMu.Lock()
					l.waitResyncRunning = false
					l.waitResyncMu.Unlock()
					return
				}
			}
			continue
		}
		l.waitResyncMu.Lock()
		if l.waitResyncDirty[sid] == generation {
			delete(l.waitResyncDirty, sid)
		}
		l.waitResyncMu.Unlock()
	}
}
