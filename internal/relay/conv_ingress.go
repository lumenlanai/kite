package relay

import (
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

const (
	convIngressCapacity = 64
	convIngressIdle     = 30 * time.Second
)

type convIngress struct {
	mu    sync.Mutex
	lanes map[string]*convLane
}

type convLane struct {
	wake     chan struct{}
	frames   [convIngressCapacity]wire.Frame
	head     int
	count    int
	replies  []wire.Frame
	replyIDs map[string]bool
	dropped  int
}

func (a *App) enqueueConvIngress(machineID, sessionID string, f wire.Frame) {
	// Verify ownership before allocating a lane. The frame handler verifies it again.
	if owner, ok := a.sessions.MachineOf(sessionID); !ok || owner != machineID {
		return
	}
	var requestID string
	if f.Type == wire.TypeConvSnapshot {
		var request struct {
			RequestID string `json:"requestId"`
		}
		if f.Decode(&request) != nil {
			return
		}
		requestID = request.RequestID
		if requestID != "" && !a.hasConvIngressWaiter(sessionID, requestID) {
			return
		}
	}
	ingress := &a.convIngress
	ingress.mu.Lock()
	defer ingress.mu.Unlock()
	lane := ingress.lanes[sessionID]
	if lane == nil {
		lane = &convLane{wake: make(chan struct{}, 1), replyIDs: make(map[string]bool)}
		ingress.lanes[sessionID] = lane
		go a.runConvLane(machineID, sessionID, lane)
	}

	switch {
	case requestID != "":
		if !lane.replyIDs[requestID] {
			lane.replyIDs[requestID] = true
			lane.replies = append(lane.replies, f)
		}
	default:
		lane.push(f)
	}
	select {
	case lane.wake <- struct{}{}:
	default:
	}
}

func (a *App) hasConvIngressWaiter(sessionID, requestID string) bool {
	router := &a.convRequests
	router.mu.Lock()
	defer router.mu.Unlock()
	for _, flight := range router.pending {
		if flight.session == sessionID && flight.id == requestID && time.Now().Before(flight.until) {
			return true
		}
	}
	return false
}

func (lane *convLane) push(frame wire.Frame) {
	remove, oldestStream := -1, -1
	for i := 0; i < lane.count; i++ {
		pending := lane.frames[(lane.head+i)%convIngressCapacity]
		switch pending.Type {
		case wire.TypeSessionWaits, wire.TypeTermQuestions:
			if pending.Type == frame.Type {
				remove = i
			}
		default:
			if oldestStream < 0 {
				oldestStream = i
			}
		}
	}
	if remove < 0 && lane.count == convIngressCapacity {
		remove = oldestStream
		lane.dropped++
	}
	if remove == 0 {
		lane.frames[lane.head] = wire.Frame{}
		lane.head = (lane.head + 1) % convIngressCapacity
		lane.count--
	} else if remove > 0 {
		for i := remove; i+1 < lane.count; i++ {
			lane.frames[(lane.head+i)%convIngressCapacity] = lane.frames[(lane.head+i+1)%convIngressCapacity]
		}
		lane.count--
	}
	lane.frames[(lane.head+lane.count)%convIngressCapacity] = frame
	lane.count++
}

func (a *App) runConvLane(machineID, sessionID string, lane *convLane) {
	timer := time.NewTimer(convIngressIdle)
	defer timer.Stop()
	ingress := &a.convIngress
	for {
		ingress.mu.Lock()
		var next wire.Frame
		var dropped int
		if len(lane.replies) > 0 {
			next = lane.replies[0]
			lane.replies[0] = wire.Frame{}
			lane.replies = lane.replies[1:]
			var response struct {
				RequestID string `json:"requestId"`
			}
			_ = next.Decode(&response)
			delete(lane.replyIDs, response.RequestID)
		} else if lane.count > 0 {
			next = lane.frames[lane.head]
			lane.frames[lane.head] = wire.Frame{}
			lane.head = (lane.head + 1) % convIngressCapacity
			lane.count--
			dropped, lane.dropped = lane.dropped, 0
		}
		ingress.mu.Unlock()
		if next.Type != "" {
			if dropped > 0 {
				request, _ := wire.NewFrame(wire.TypeConvSnapshotRequest, wire.ConvSnapshotRequest{SessionID: sessionID})
				sent := false
				if owner, ok := a.sessions.MachineOf(sessionID); ok && owner == machineID {
					sent = a.hub.SendToDaemon(machineID, request)
				}
				a.log.Info("对话入站积压后重取快照", zap.String("machine", machineID),
					zap.String("session", sessionID), zap.Int("dropped", dropped), zap.Bool("requested", sent))
			}
			a.handleDaemonFrame(machineID, next)
			timer.Reset(convIngressIdle)
			continue
		}

		select {
		case <-lane.wake:
		case <-timer.C:
			ingress.mu.Lock()
			if lane.count == 0 && len(lane.replies) == 0 {
				delete(ingress.lanes, sessionID)
				ingress.mu.Unlock()
				return
			}
			ingress.mu.Unlock()
		}
	}
}
