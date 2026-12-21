package relay

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/lumenlanai/kite/wire"
)

// 「问这台机器上的这一家 CLI 要一份可选模型清单」这条同步链路。
//
// 🔴 为什么是同步等，而不是像整机重探那样发完就走：用户点的是设置页上的「刷新」按钮，
// 他要的是**这一刻的事实**。发完就走的话界面只能自己猜什么时候好了——转个圈、赌一把、
// 到点显示旧清单，而旧清单恰恰是这次刷新要推翻的东西。
//
// 🔴 为什么按「机器 × 这一家」而不是复用整机重探：那一趟要在目标机上起一个真的 CLI 进程、
// 约十几秒（不发 prompt、零推理、零计费）。整机重探会把这个代价乘以九家。

const maxAgentRunOptionsPending = 256

// agentRunOptionsWait 是等一次探测回来的上限。
//
// 上下都有硬边界，45s 是夹在中间选的，别随手改：
//   - **下界**：目标机那边自己有 30s 的探测上限（runOptionsTTYTimeout）。比它短的话，
//     明明马上要回来的结果会被我们自己判死。
//   - **上界**：生产上控制台的 `/api/` 走 nginx 默认的 60s 读超时
//     （deployments/production/nginx-kiteapp.conf 没为它单独设值）。超过 60s，用户看到的
//     不是我们那句「这一次没读到」，而是一个说不清缘由的网关错误。
var agentRunOptionsWait = 45 * time.Second

type agentRunOptionsRouter = targetReplyRouter[wire.AgentRunOptionsResponse]

func newAgentRunOptionsRouter() *agentRunOptionsRouter {
	return newTargetReplyRouter(maxAgentRunOptionsPending, func(v wire.AgentRunOptionsResponse) string { return v.ReqID })
}

var (
	errAgentRunOptionsOffline = errors.New("target daemon offline")
	errAgentRunOptionsBusy    = errors.New("run options prober busy")
)

// requestAgentRunOptions 让目标机去问那一家 CLI 要清单，并同步等它回来。
func (a *App) requestAgentRunOptions(
	ctx context.Context,
	machineID, agent string,
) (wire.AgentRunOptionsResponse, error) {
	request := wire.AgentRunOptionsRequest{ReqID: uuid.NewString(), Agent: agent}
	ch, ok := a.agentRunOptionReqs.register(request.ReqID, machineID)
	if !ok {
		return wire.AgentRunOptionsResponse{}, errAgentRunOptionsBusy
	}
	defer a.agentRunOptionReqs.cancel(request.ReqID)
	frame, err := wire.NewFrame(wire.TypeAgentRunOptionsRequest, request)
	if err != nil {
		return wire.AgentRunOptionsResponse{}, err
	}
	if err := a.hub.SendToDaemonChecked(machineID, frame); err != nil {
		if err.Error() == "machine_offline" {
			err = errAgentRunOptionsOffline
		}
		return wire.AgentRunOptionsResponse{}, err
	}
	waitCtx, cancel := context.WithTimeout(ctx, agentRunOptionsWait)
	defer cancel()
	select {
	case response := <-ch:
		return response, nil
	case <-waitCtx.Done():
		return wire.AgentRunOptionsResponse{}, waitCtx.Err()
	}
}

func (a *App) handleAgentRunOptionsResponse(machineID string, frame wire.Frame) {
	var response wire.AgentRunOptionsResponse
	if frame.Decode(&response) != nil || response.ReqID == "" {
		return
	}
	a.agentRunOptionReqs.deliver(machineID, canonRunOptionsResponse(response))
}

// canonRunOptionsResponse 把一次读取的结果换成规范键：带 ModelOptions 的是新 daemon 的规范写法，直接采用；
// 其余是原生写法，一次性换算并为每项建 ModelOption{Native: 原值}。之后缓存、网页与 MCP 都只见到键。
func canonRunOptionsResponse(r wire.AgentRunOptionsResponse) wire.AgentRunOptionsResponse {
	facts := canonAgentModelFacts(r.Agent, r.Models, r.ModelLabels, r.ModelEfforts, "", r.ModelOptions)
	r.Models, r.ModelLabels, r.ModelEfforts, r.ModelOptions = facts.Models, facts.Labels, facts.Efforts, facts.Options
	return r
}

// labelAgentRunOptions uses the same catalog label rules as the read projections.
func labelAgentRunOptions(agent string, response wire.AgentRunOptionsResponse) wire.AgentRunOptionsResponse {
	response.ModelLabels = labelsForModelCatalog(agent, response.Models, "", response.ModelLabels, response.ModelOptions)
	return response
}
