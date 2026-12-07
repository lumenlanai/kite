package relay

import (
	"fmt"
	"time"

	"github.com/lumenlanai/kite/wire"
)

func (h *Hub) daemonSupportsRemoteShellV2(machine string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	c := h.daemons[machine]
	return c != nil && c.remoteShellV2Cap
}

// Compute the watchdog only after approval and against the current target connection.
// An older daemon must never silently shorten a requested long run.
func (a *App) remoteShellDispatchTimeout(target string, f wire.Frame) (time.Duration, error) {
	var req wire.RemoteExecRequest
	if err := f.Decode(&req); err != nil {
		return 0, err
	}
	if req.TimeoutMs > wire.RemoteShellMaxTimeout.Milliseconds() {
		return 0, fmt.Errorf("requested shell timeout exceeds maximum 3600 seconds")
	}
	d := wire.RemoteShellTimeout(req.TimeoutMs)
	if len(req.Argv) == 0 && d > wire.RemoteShellLegacyMaxTimeout && !a.hub.daemonSupportsRemoteShellV2(target) {
		return 0, fmt.Errorf("target daemon requires upgrade for this shell timeout; current maximum is 600 seconds")
	}
	if req.TimeoutMs <= 0 && a.remoteReqTimeout > 0 {
		return a.remoteReqTimeout, nil
	}
	return d + wire.RemoteShellReplySlack, nil
}
