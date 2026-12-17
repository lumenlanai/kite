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

type convIngressFrame struct {
	wire.Frame
	gen uint64
}

type convLane struct {
	wake   chan struct{}
	frames [convIngressCapacity]convIngressFrame
	// fragment marks a slot holding one part of a multi-part waits snapshot
	// (SnapshotID with Part 1..N). Parts never merge: each one is needed to
	// assemble the set, so they queue and evict like stream frames.
	fragment [convIngressCapacity]bool
	head     int
	count    int
	replies  []convIngressFrame
	replyIDs map[string]bool
	dropped  int
	lastSlow time.Time
}

func (a *App) enqueueConvIngress(machineID, sessionID string, f wire.Frame, gen uint64) {
	item := convIngressFrame{Frame: f, gen: gen}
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
		if requestID != "" && !a.hasConvIngressWaiter(machineID, gen, sessionID, requestID) {
			// A reply past its deadline still answers whoever waits on it.
			a.expireConvSnapshotFlight(machineID, gen, sessionID, requestID)
			return
		}
	}
	fragment := false
	if f.Type == wire.TypeSessionWaits {
		var part struct {
			SnapshotID string `json:"snapshotId"`
		}
		fragment = f.Decode(&part) == nil && part.SnapshotID != ""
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
			lane.replies = append(lane.replies, item)
		}
	default:
		lane.push(item, fragment)
	}
	select {
	case lane.wake <- struct{}{}:
	default:
	}
}

func (a *App) hasConvIngressWaiter(machine string, gen uint64, sessionID, requestID string) bool {
	router := &a.convRequests
	router.mu.Lock()
	defer router.mu.Unlock()
	for _, flight := range router.pending {
		if flight.matches(machine, gen, sessionID, requestID) && router.clock().Before(flight.deadline) {
			return true
		}
	}
	return false
}

func (lane *convLane) push(frame convIngressFrame, fragment bool) {
	remove, oldestStream := -1, -1
	for i := 0; i < lane.count; i++ {
		at := (lane.head + i) % convIngressCapacity
		pending := lane.frames[at]
		switch {
		case (pending.Type == wire.TypeSessionWaits || pending.Type == wire.TypeTermQuestions) && !lane.fragment[at]:
			if pending.Type == frame.Type && !fragment {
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
		lane.frames[lane.head] = convIngressFrame{}
		lane.fragment[lane.head] = false
		lane.head = (lane.head + 1) % convIngressCapacity
		lane.count--
	} else if remove > 0 {
		for i := remove; i+1 < lane.count; i++ {
			to, from := (lane.head+i)%convIngressCapacity, (lane.head+i+1)%convIngressCapacity
			lane.frames[to], lane.fragment[to] = lane.frames[from], lane.fragment[from]
		}
		lane.count--
	}
	at := (lane.head + lane.count) % convIngressCapacity
	lane.frames[at], lane.fragment[at] = frame, fragment
	lane.count++
}

func (a *App) runConvLane(machineID, sessionID string, lane *convLane) {
	timer := time.NewTimer(convIngressIdle)
	defer timer.Stop()
	retryTimer := time.NewTimer(time.Second)
	retryTimer.Stop()
	defer retryTimer.Stop()
	var retry <-chan time.Time
	retryDue := false
	ingress := &a.convIngress
	for {
		ingress.mu.Lock()
		var next convIngressFrame
		var replyID string
		dropped := 0
		if len(lane.replies) > 0 {
			next = lane.replies[0]
			lane.replies[0] = convIngressFrame{}
			lane.replies = lane.replies[1:]
			var response struct {
				RequestID string `json:"requestId"`
			}
			_ = next.Decode(&response)
			replyID = response.RequestID
			delete(lane.replyIDs, replyID)
		} else if lane.count > 0 {
			next = lane.frames[lane.head]
			lane.frames[lane.head] = convIngressFrame{}
			lane.fragment[lane.head] = false
			lane.head = (lane.head + 1) % convIngressCapacity
			lane.count--
		}
		if (next.Type != "" && replyID == "") || retryDue {
			dropped, lane.dropped = lane.dropped, 0
		}
		retryDue = false
		ingress.mu.Unlock()
		expired := replyID != "" && !a.hasConvIngressWaiter(machineID, next.gen, sessionID, replyID)
		if expired {
			// Queued in time but dequeued past the deadline: the waiters get an
			// explicit error and the reply counts as dropped, so a fresh snapshot is requested.
			a.expireConvSnapshotFlight(machineID, next.gen, sessionID, replyID)
			next = convIngressFrame{}
			dropped++
		}
		if dropped > 0 {
			if a.requestConvResync(machineID, sessionID, dropped) {
				retry = nil
			} else {
				// Keep the gap until a request leaves; the next pass tries again.
				ingress.mu.Lock()
				lane.dropped += dropped
				ingress.mu.Unlock()
				// The lane's next frame is the primary signal; this only covers a quiet lane.
				retryTimer.Reset(time.Second)
				retry = retryTimer.C
			}
		}
		if next.Type != "" {
			started := time.Now()
			a.handleDaemonFrame(machineID, next.Frame, next.gen)
			if elapsed := time.Since(started); elapsed > 2*time.Second && started.Sub(lane.lastSlow) >= time.Minute {
				lane.lastSlow = started
				a.log.Warn("对话入站处理偏慢", zap.String("session", sessionID), zap.String("type", string(next.Type)),
					zap.Int64("elapsedMs", elapsed.Milliseconds()))
			}
			timer.Reset(convIngressIdle)
			continue
		}
		if expired {
			continue
		}

		select {
		case <-lane.wake:
		case <-retry:
			retry, retryDue = nil, true
		case <-timer.C:
			ingress.mu.Lock()
			if lane.count == 0 && len(lane.replies) == 0 {
				delete(ingress.lanes, sessionID)
				abandoned := lane.dropped
				ingress.mu.Unlock()
				if abandoned > 0 {
					a.log.Warn("对话入站重取快照一直没发出，放弃", zap.String("machine", machineID),
						zap.String("session", sessionID), zap.Int("dropped", abandoned))
				}
				return
			}
			ingress.mu.Unlock()
		}
	}
}

// requestConvResync asks the daemon for a fresh snapshot after the lane lost
// frames. It reports false only when the request could not leave while the
// session still belongs to this machine, so the caller keeps the gap and retries.
func (a *App) requestConvResync(machineID, sessionID string, dropped int) bool {
	owner, ok := a.sessions.MachineOf(sessionID)
	if !ok || owner != machineID {
		return true // The session left this machine: nobody here can answer.
	}
	request, err := wire.NewFrame(wire.TypeConvSnapshotRequest, wire.ConvSnapshotRequest{SessionID: sessionID})
	sent := err == nil && a.hub.SendToDaemon(machineID, request)
	a.log.Info("对话入站积压后重取快照", zap.String("machine", machineID),
		zap.String("session", sessionID), zap.Int("dropped", dropped), zap.Bool("requested", sent))
	return sent
}

// expireConvSnapshotFlight answers every waiter of a snapshot flight whose reply
// was dequeued after its deadline with an explicit busy code instead of silence.
func (a *App) expireConvSnapshotFlight(machine string, gen uint64, session, requestID string) {
	r := &a.convRequests
	r.mu.Lock()
	flight := r.takeFlight(func(f *convSnapshotFlight) bool {
		return f.matches(machine, gen, session, requestID) && !r.clock().Before(f.deadline)
	})
	r.mu.Unlock()
	if flight != nil {
		go a.settleDenied(flight, wire.ConvSnapshotDeniedBusy)
	}
}

// forwardIngressConversation passes on the connection generation the conv lane
// received the frame under; frames handled outside the lane carry none.
func (a *App) forwardIngressConversation(machine string, f wire.Frame, ingressGen []uint64) {
	var gen uint64
	if len(ingressGen) != 0 {
		gen = ingressGen[0]
	}
	a.forwardConversation(machine, gen, f)
}
