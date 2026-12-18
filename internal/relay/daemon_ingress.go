package relay

import (
	"encoding/json"
	"sync"

	"github.com/gorilla/websocket"

	"github.com/lumenlanai/kite/wire"
)

const daemonIngressMaxBytes = 32 << 20

type daemonIngress struct {
	main, reply *daemonIngressLane
	workers     sync.WaitGroup
}

type daemonIngressMessage struct {
	messageType int
	data        []byte
	reply       wire.Frame
	size        int
}

// Each lane has one producer (the read loop) and one consumer.
type daemonIngressLane struct {
	frames chan daemonIngressMessage
	space  chan struct{}
	mu     sync.Mutex
	bytes  int
}

func newDaemonIngressLane(frames int) *daemonIngressLane {
	return &daemonIngressLane{
		frames: make(chan daemonIngressMessage, frames),
		space:  make(chan struct{}, 1),
	}
}

func (l *daemonIngressLane) enqueue(closed <-chan struct{}, message daemonIngressMessage) bool {
	for {
		select {
		case <-closed:
			return false
		default:
		}
		l.mu.Lock()
		if len(l.frames) < cap(l.frames) && l.bytes+message.size <= daemonIngressMaxBytes {
			l.bytes += message.size
			l.frames <- message
			l.mu.Unlock()
			return true
		}
		l.mu.Unlock()
		select {
		case <-closed:
			return false
		case <-l.space:
		}
	}
}

func (l *daemonIngressLane) consume(dispatch func(daemonIngressMessage) bool) {
	for message := range l.frames {
		l.mu.Lock()
		l.bytes -= message.size
		l.mu.Unlock()
		select {
		case l.space <- struct{}{}:
		default:
		}
		if !dispatch(message) {
			return
		}
	}
}

func (a *App) startDaemonIngress(machineID string, conn *wsConn) *daemonIngress {
	ingress := &daemonIngress{main: newDaemonIngressLane(1024), reply: newDaemonIngressLane(256)}
	ingress.workers.Add(2)
	go func() {
		defer ingress.workers.Done()
		ingress.main.consume(func(message daemonIngressMessage) bool {
			if !a.dispatchCurrentDaemonMessage(machineID, conn, message.messageType, message.data) {
				conn.close()
				return false
			}
			return true
		})
	}()
	go func() {
		defer ingress.workers.Done()
		ingress.reply.consume(func(message daemonIngressMessage) bool {
			return a.dispatchDaemonReply(machineID, conn, message.reply)
		})
	}()
	return ingress
}

func (i *daemonIngress) finish() {
	close(i.main.frames)
	close(i.reply.frames)
	i.workers.Wait()
}

func replyLaneFrame(mt int, data []byte) (wire.Frame, bool) {
	var f wire.Frame
	if mt != websocket.TextMessage || json.Unmarshal(data, &f) != nil || f.DeliveryID != "" || f.SessionSeq != 0 {
		return wire.Frame{}, false
	}
	switch f.Type {
	case wire.TypeFileTreeResponse, wire.TypeFileStatResponse, wire.TypeFileReadResponse,
		wire.TypeSessionChangesResponse, wire.TypeSessionFileDiffResponse, wire.TypeTermSnapshotResp,
		wire.TypeDirListResponse, wire.TypeGitStatusResponse, wire.TypeConvSnapshotDenied:
		return f, true
	case wire.TypeConvSnapshot:
		var request struct {
			RequestID string `json:"requestId"`
		}
		return f, f.Decode(&request) == nil && request.RequestID != ""
	default:
		return wire.Frame{}, false
	}
}

func (a *App) dispatchDaemonReply(machineID string, conn *wsConn, f wire.Frame) bool {
	if !a.hub.isCurrentDaemon(machineID, conn) {
		conn.close()
		return false
	}
	a.registry.Touch(machineID)
	switch f.Type {
	case wire.TypeConvSnapshot:
		var env struct {
			SessionID string `json:"sessionId"`
		}
		if f.Decode(&env) == nil {
			a.enqueueConvIngress(machineID, env.SessionID, f, conn.admissionGen)
		}
	case wire.TypeConvSnapshotDenied:
		a.handleDaemonConnectionFrame(machineID, conn, f)
	default:
		a.handleDaemonFrame(machineID, f)
	}
	return true
}
