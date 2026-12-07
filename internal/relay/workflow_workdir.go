package relay

import (
	"github.com/lumenlanai/kite/wire"
)

// relay 这一侧的 action.workdir.* 发送与等待（契约见 internal/wire/action_workdir.go）。

const maxActionWorkdirPending = 256

type actionWorkdirRouter = targetReplyRouter[wire.ActionWorkdirResponse]

func newActionWorkdirRouter() *actionWorkdirRouter {
	return newTargetReplyRouter(maxActionWorkdirPending, func(v wire.ActionWorkdirResponse) string { return v.ReqID })
}

func (a *App) handleActionWorkdirResponse(machineID string, frame wire.Frame) {
	var response wire.ActionWorkdirResponse
	if frame.Decode(&response) != nil || response.ReqID == "" {
		return
	}
	a.actionWorkdirs.deliver(machineID, response)
}
