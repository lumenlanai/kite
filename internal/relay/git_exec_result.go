package relay

import "github.com/lumenlanai/kite/wire"

// gitExecResult 把 daemon 响应折算成审计 Result 稳定串（ok / refused / error / unknown）。
func gitExecResult(ev wire.GitExecResponse) string {
	switch {
	case ev.Ok:
		return "ok"
	case ev.Refused != "":
		return "refused"
	case ev.Error != "":
		return "error"
	default:
		return "unknown"
	}
}
