package relay

import (
	"context"
	"encoding/json"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/wire"
)

// Capture this connection, never rediscover a replacement socket after I/O.
func (a *App) startAgentKeyPeer(machine, owner string, c *wsConn, h wire.Hello) {
	if !c.agentKeyCap || a.agentKeys == nil {
		return
	}
	p := &ext.AgentKeyPeer{ID: machine, Owner: owner, Name: h.Hostname, Boot: h.BootID, V2: c.agentKeyV2, Current: func() bool { return a.hub.isCurrentDaemon(machine, c) }, Send: func(f wire.Frame) bool {
		sent := false
		a.hub.dispatchCurrentDaemon(machine, c, func() { sent = c.enqueue(f) })
		return sent
	}}
	c.agentKeyPeer = p
	c.agentKeyFrames = make(chan wire.Frame, sendBufferSize)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), runtimeReleaseFrameTimeout)
		err := a.agentKeys.Hello(ctx, p)
		a.observeAgentKeyFacts(machine, h.Agents)
		cancel()
		if err != nil {
			a.log.Warn("relay: runtime hello reconciliation incomplete", zap.String("machine", machine))
		}
		for {
			select {
			case <-c.closed:
				return
			case f := <-c.agentKeyFrames:
				if c.containerMode && f.Type == wire.TypeAgentKeyRelease {
					release := a.containerProduct.ReleaseKey
					if release == nil {
						continue
					}
					handled, err := release(machine, p, f)
					if !handled {
						continue
					}
					if err != nil {
						var request wire.AgentKeyRelease
						if f.Decode(&request) == nil {
							failed, _ := wire.NewFrame(wire.TypeAgentKeyFailed, wire.AgentKeyFailed{ReqID: request.ReqID, Code: ext.ContainerKeyMissing})
							p.Send(failed)
						}
					}
				} else {
					a.agentKeys.Handle(context.Background(), p, f)
				}
			}
		}
	}()
}

func (a *App) dispatchAgentKeyFrame(machine string, c *wsConn, data []byte) (bool, bool) {
	var f wire.Frame
	if json.Unmarshal(data, &f) != nil {
		return false, false
	}
	switch f.Type {
	case wire.TypeAgentKeyRelease, wire.TypeAgentKeyDelivered, wire.TypeAgentKeyClose:
	default:
		return false, false
	}
	if !a.hub.isCurrentDaemon(machine, c) {
		return true, false
	}
	a.registry.Touch(machine)
	if c.agentKeyFrames == nil {
		return true, true
	}
	select {
	case c.agentKeyFrames <- f:
	default:
		a.log.Warn("relay: 密钥帧处理积压，断开让 daemon 重连", zap.String("machine", machine), zap.String("type", string(f.Type)), zap.Int("queued", len(c.agentKeyFrames)))
		c.close()
	}
	return true, true
}
