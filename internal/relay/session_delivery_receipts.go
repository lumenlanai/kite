package relay

import (
	"reflect"
	"sync"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

type deliveryReceipt struct {
	machine string
	result  wire.TermDelivered
}
type deliveryReceiptQueue struct {
	mu    sync.Mutex
	lanes map[string][]deliveryReceipt
}

func (q *deliveryReceiptQueue) enqueue(a *App, machine string, res wire.TermDelivered) {
	s, ok := a.sessions.Get(res.SessionID)
	if !ok || s.MachineID != machine {
		return
	}
	q.mu.Lock()
	if q.lanes == nil {
		q.lanes = map[string][]deliveryReceipt{}
	}
	lane, running := q.lanes[res.SessionID]
	for _, old := range lane {
		if old.machine == machine && reflect.DeepEqual(old.result, res) {
			q.mu.Unlock()
			return
		}
	}
	if len(lane) >= 256 {
		q.mu.Unlock()
		a.log.Warn("delivery receipt lane full; pending delivery will retry", zap.String("session", res.SessionID))
		return
	}
	q.lanes[res.SessionID] = append(lane, deliveryReceipt{machine, res})
	q.mu.Unlock()
	if !running {
		go q.work(a, res.SessionID)
	}
}
func (q *deliveryReceiptQueue) work(a *App, sid string) {
	for {
		q.mu.Lock()
		lane := q.lanes[sid]
		if len(lane) == 0 {
			delete(q.lanes, sid)
			q.mu.Unlock()
			return
		}
		item := lane[0]
		q.lanes[sid] = lane[1:]
		q.mu.Unlock()
		a.noteSessionDelivered(item.machine, item.result)
	}
}
