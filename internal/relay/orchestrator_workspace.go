package relay

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/lumenlanai/kite/wire"
)

const maxActionWorkspacePending = 1024

type actionWorkspacePending struct {
	machineID string
	response  chan wire.ActionWorkspaceResolveResponse
}

type actionWorkspaceReqRouter struct {
	mu sync.Mutex
	m  map[string]actionWorkspacePending
}

func newActionWorkspaceReqRouter() *actionWorkspaceReqRouter {
	return &actionWorkspaceReqRouter{m: make(map[string]actionWorkspacePending)}
}

func (r *actionWorkspaceReqRouter) register(reqID, machineID string) (chan wire.ActionWorkspaceResolveResponse, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.m) >= maxActionWorkspacePending {
		return nil, false
	}
	if _, exists := r.m[reqID]; exists {
		return nil, false
	}
	ch := make(chan wire.ActionWorkspaceResolveResponse, 1)
	r.m[reqID] = actionWorkspacePending{machineID: machineID, response: ch}
	return ch, true
}

func (r *actionWorkspaceReqRouter) cancel(reqID string) {
	r.mu.Lock()
	delete(r.m, reqID)
	r.mu.Unlock()
}

func (r *actionWorkspaceReqRouter) deliver(
	machineID string,
	response wire.ActionWorkspaceResolveResponse,
) bool {
	r.mu.Lock()
	pending, found := r.m[response.ReqID]
	if found && pending.machineID == machineID {
		delete(r.m, response.ReqID)
	} else {
		found = false
	}
	r.mu.Unlock()
	if !found {
		return false
	}
	pending.response <- response
	return true
}

func (a *App) resolveActionWorkspace(
	ctx context.Context,
	owner, machineID, workspace, gitRef string,
) (wire.ActionWorkspaceResolveResponse, error) {
	response, err := a.resolveActionWorkspaceResponse(ctx, owner, machineID, workspace, gitRef)
	if err != nil {
		return wire.ActionWorkspaceResolveResponse{}, err
	}
	if response.ErrorCode != "" || response.CanonicalWorkspace == "" {
		return wire.ActionWorkspaceResolveResponse{}, errors.New(response.Message)
	}
	return response, nil
}

// resolveActionWorkspaceResponse 把目标机的**原话**交回来，不把两类失败拍平成一个 error。
//
// 两类失败的语义天差地别：
//   - 返回 error —— **问不出来**：机器离线、这台 daemon 还兜不住工作区限制、超时。
//   - 返回 response.ErrorCode —— 目标机明确回答了「这个工作区不行」。
//
// 派发那条路两者都是失败，拍平无妨；而预检要拿它去给领队标注清单，混为一谈就成了
// 「凭一次网络抖动在领队面前判一台好机器死刑」。
func (a *App) resolveActionWorkspaceResponse(
	ctx context.Context,
	owner, machineID, workspace, gitRef string,
) (wire.ActionWorkspaceResolveResponse, error) {
	scope, active, err := a.effectiveScope(owner, machineID)
	if err != nil || !active {
		if err == nil {
			err = errors.New("machine scope unavailable")
		}
		return wire.ActionWorkspaceResolveResponse{}, err
	}
	policy, valid := workspacePolicyFromScope(scope)
	if !valid || !a.daemonCanEnforceWorkspacePolicy(machineID, policy) {
		return wire.ActionWorkspaceResolveResponse{}, errors.New("workspace jail unavailable")
	}
	req := wire.ActionWorkspaceResolveRequest{
		ReqID: uuid.NewString(), Workspace: workspace, GitRef: gitRef, WorkspacePolicy: policy,
	}
	ch, ok := a.actionWorkspaceReqs.register(req.ReqID, machineID)
	if !ok {
		return wire.ActionWorkspaceResolveResponse{}, errors.New("workspace resolver busy")
	}
	defer a.actionWorkspaceReqs.cancel(req.ReqID)
	frame, err := wire.NewFrame(wire.TypeActionWorkspaceResolveRequest, req)
	if err != nil {
		return wire.ActionWorkspaceResolveResponse{}, err
	}
	if !a.hub.SendToDaemon(machineID, frame) {
		return wire.ActionWorkspaceResolveResponse{}, errors.New("target daemon offline")
	}
	waitCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	select {
	case response := <-ch:
		return response, nil
	case <-waitCtx.Done():
		return wire.ActionWorkspaceResolveResponse{}, waitCtx.Err()
	}
}

func (a *App) handleActionWorkspaceResolveResponse(machineID string, frame wire.Frame) {
	var response wire.ActionWorkspaceResolveResponse
	if frame.Decode(&response) != nil || response.ReqID == "" {
		return
	}
	a.actionWorkspaceReqs.deliver(machineID, response)
}
