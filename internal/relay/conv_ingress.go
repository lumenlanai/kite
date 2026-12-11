package relay

import (
	"sync"
	"time"

	"github.com/lumenlanai/kite/wire"
)

const (
	convIngressCapacity = 64
	convIngressIdle     = 30 * time.Second
)

type convIngress struct {
	mu    sync.Mutex
	lanes map[string]*convLane
	gen   uint64
}

type convLane struct {
	ch      chan convIngressFrame
	gen     uint64
	senders int // enqueuers waiting outside convIngress.mu
}

type convIngressFrame struct {
	machineID string
	f         wire.Frame
}

func (a *App) enqueueConvIngress(machineID, sessionID string, f wire.Frame) {
	if sessionID == "" {
		a.handleDaemonFrame(machineID, f)
		return
	}
	// Check the in-memory owner before allocating or sharing a lane. The frame
	// handler rechecks ownership when the queued frame is processed.
	if owner, ok := a.sessions.MachineOf(sessionID); !ok || owner != machineID {
		return
	}
	ingress := &a.convIngress
	ingress.mu.Lock()
	lane := ingress.lanes[sessionID]
	if lane == nil {
		ingress.gen++
		lane = &convLane{ch: make(chan convIngressFrame, convIngressCapacity), gen: ingress.gen}
		ingress.lanes[sessionID] = lane
		go a.runConvLane(sessionID, lane)
	}
	frame := convIngressFrame{machineID: machineID, f: f}
	select {
	case lane.ch <- frame:
		ingress.mu.Unlock()
	default:
		// Backpressure may hold this machine's read loop. Keep the table unlocked
		// so enqueuers for other machines can still access their lanes.
		lane.senders++
		ingress.mu.Unlock()
		lane.ch <- frame
		ingress.mu.Lock()
		lane.senders--
		ingress.mu.Unlock()
	}
}

func (a *App) runConvLane(sessionID string, lane *convLane) {
	timer := time.NewTimer(convIngressIdle)
	defer timer.Stop()
	for {
		select {
		case msg := <-lane.ch:
			a.handleDaemonFrame(msg.machineID, msg.f)
		case <-timer.C:
			ingress := &a.convIngress
			ingress.mu.Lock()
			// Only this generation may retire its entry. Check for new frames and
			// blocked senders under the same lock that publishes the lane.
			current := ingress.lanes[sessionID]
			if current == nil || current.gen != lane.gen {
				ingress.mu.Unlock()
				return
			}
			if len(lane.ch) == 0 && lane.senders == 0 {
				delete(ingress.lanes, sessionID)
				ingress.mu.Unlock()
				return
			}
			ingress.mu.Unlock()
		}
		timer.Reset(convIngressIdle)
	}
}
