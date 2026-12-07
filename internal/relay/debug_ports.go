package relay

import (
	"net/http"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

// ── 「这台机器上现在有什么在跑」──
//
// 用户要把一个调试页开出来看，第一件事是知道有哪些端口在监听。手输端口号也能用，
// 但每次都要先切回那台机器去看一眼——本版要去掉的正是这种来回。
//
// 请求走 relay→daemon→relay 一个来回，按 reqId 匹配（与 agent.quota 同一形态）。

// debugPortsWait 是等 daemon 回话的上界。数端口正常在毫秒级；给上界是为了让界面
// 在机器忽然卡住时也有一个确定的结局，而不是转圈到用户放弃。
const debugPortsWait = 8 * time.Second

// debugPortsRouter 按 reqId 把 daemon 的回答送回等它的那个请求。
type debugPortsRouter struct {
	mu       sync.Mutex
	pending  map[string]chan wire.DebugPortsResponse
	machines map[string]string
}

func newDebugPortsRouter() *debugPortsRouter {
	return &debugPortsRouter{pending: map[string]chan wire.DebugPortsResponse{}, machines: map[string]string{}}
}

func (r *debugPortsRouter) awaitMachine(reqID, machine string) chan wire.DebugPortsResponse {
	ch := make(chan wire.DebugPortsResponse, 1)
	r.mu.Lock()
	r.pending[reqID] = ch
	r.machines[reqID] = machine
	r.mu.Unlock()
	return ch
}

func (r *debugPortsRouter) cancel(reqID string) {
	r.mu.Lock()
	delete(r.pending, reqID)
	delete(r.machines, reqID)
	r.mu.Unlock()
}

func (r *debugPortsRouter) deliverMachine(machine string, resp wire.DebugPortsResponse) {
	r.mu.Lock()
	if expected := r.machines[resp.ReqID]; expected != "" && expected != machine {
		r.mu.Unlock()
		return
	}
	ch, ok := r.pending[resp.ReqID]
	delete(r.pending, resp.ReqID)
	delete(r.machines, resp.ReqID)
	r.mu.Unlock()
	if ok {
		ch <- resp
	}
}

// handleDebugPortsResponse 收下 daemon 的回答。状态不在白名单一律 fail-close——
// 不让一个没见过的状态穿过去，被界面当成「正常但空」。
func (a *App) handleDebugPortsResponse(machineID string, f wire.Frame) {
	var resp wire.DebugPortsResponse
	if f.Decode(&resp) != nil || resp.ReqID == "" {
		return
	}
	if !resp.Status.Valid() {
		a.log.Warn("relay: daemon 回了未知的端口探测状态，按不可用处理",
			zap.String("machine", machineID), zap.String("status", string(resp.Status)))
		resp.Status = wire.DebugPortsStatusUnavailable
		resp.Ports = nil
	}
	a.debugPorts.deliverMachine(machineID, resp)
}

// listeningPortsView 是回给前端的一条端口。
type listeningPortsView struct {
	Port    int    `json:"port"`
	PID     int    `json:"pid,omitempty"`
	Command string `json:"command,omitempty"`
	// Openable 说明这个端口能不能开成隧道。不能开的也照样列出来——用户看得见「它在那儿、
	// 但不给开」比凭空消失强，界面据此置灰并说明原因。
	Openable bool   `json:"openable"`
	Reason   string `json:"reason,omitempty"` // 不可开时的码（前端查文案）
}

// getListeningPorts 列出一台机器上在监听的本机端口（GET /v1/machines/:id/listening-ports）。
func (a *App) getListeningPorts(c *gin.Context) {
	machineID := c.Param("id")
	actor := webActor(c)
	if !a.guardMachineOwner(c, machineID, actor) {
		return
	}
	if !a.hub.DaemonOnline(machineID) {
		c.JSON(http.StatusConflict, gin.H{"code": "machine.offline"})
		return
	}
	if !a.hub.DaemonSupportsDebugPorts(machineID) {
		c.JSON(http.StatusConflict, gin.H{"code": "machine.upgrade_required"})
		return
	}

	reqID := uuid.NewString()
	ch := a.debugPorts.awaitMachine(reqID, machineID)
	defer a.debugPorts.cancel(reqID)

	f, err := wire.NewFrame(wire.TypeDebugPortsRequest, wire.DebugPortsRequest{ReqID: reqID})
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"code": "ports.request_failed"})
		return
	}
	f.MachineID = machineID
	if !a.hub.SendToDaemon(machineID, f) {
		c.JSON(http.StatusConflict, gin.H{"code": "machine.offline"})
		return
	}

	select {
	case resp := <-ch:
		if resp.Status != wire.DebugPortsStatusOK {
			// 探不了就说探不了，不回一个空列表冒充「没有端口在跑」。
			c.JSON(http.StatusOK, gin.H{"status": "unavailable", "ports": []listeningPortsView{}})
			return
		}
		out := make([]listeningPortsView, 0, len(resp.Ports))
		for _, p := range resp.Ports {
			reason, ok := portAllowedForTunnel(p.Port, a.cfg.TunnelBlockedPorts)
			out = append(out, listeningPortsView{
				Port: p.Port, PID: p.PID, Command: p.Command,
				Openable: ok, Reason: reason,
			})
		}
		c.JSON(http.StatusOK, gin.H{"status": "ok", "ports": out})
	case <-time.After(debugPortsWait):
		c.JSON(http.StatusGatewayTimeout, gin.H{"code": "ports.timeout"})
	}
}
