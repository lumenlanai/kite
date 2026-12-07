package daemon

import (
	"context"
	"sort"
	"time"

	"github.com/lumenlanai/kite/wire"
)

// listDebugPorts 数一遍本机在监听的 TCP 端口。
//
// 探针本身是已投产的那一个（`listeningTCPPorts`，宿主命名空间里数 LISTEN），
// 这里只把它的结果整理成 wire 形态。**探不了与探到零个必须分得开**：前者要说清原因，
// 后者是「现在没有在跑的调试页」——糊成一句会让用户以为功能坏了。
func listDebugPorts(ctx context.Context, reqID string) wire.DebugPortsResponse {
	ctx, cancel := context.WithTimeout(ctx, debugPortsProbeTimeout)
	defer cancel()

	listening, note := listeningTCPPorts(ctx)
	if note != "" && len(listening) == 0 {
		// 探针自己说不出话，且一个端口都没数到：如实回「探不了」，不冒充「没有端口」。
		return wire.DebugPortsResponse{ReqID: reqID, Status: wire.DebugPortsStatusUnavailable, Note: note}
	}
	ports := make([]wire.DebugPort, 0, len(listening))
	for port, owner := range listening {
		ports = append(ports, wire.DebugPort{Port: port, PID: owner.PID, Command: owner.Command})
	}
	sort.Slice(ports, func(i, j int) bool { return ports[i].Port < ports[j].Port })
	return wire.DebugPortsResponse{ReqID: reqID, Status: wire.DebugPortsStatusOK, Ports: ports, Note: note}
}

// debugPortsProbeTimeout 是数端口的预算。它只读 /proc 或拉一次 ss/netstat，正常在毫秒级；
// 给一个上界是为了别让一次卡住的系统调用把这条请求永远挂着。
const debugPortsProbeTimeout = 5 * time.Second
