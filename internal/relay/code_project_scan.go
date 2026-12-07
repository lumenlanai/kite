package relay

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/lumenlanai/kite/wire"
)

// ── 现场扫机群（的 list_workspaces）────────────────
//
// 🔴 这条路**不吃记忆**：结果全部来自这一刻对 daemon 的真实扫描。
// 记忆里没有、或者用户把上下文层关了，智能体照样看得到机群上真实有什么——
// **记忆是简化，不是前提**（红线 2）。
//
// 复用既有的 dir.list git 视图（daemon 已经在扫 git 仓）。
// 那条链原本是 web 发起、响应直接广播回 web；这里加一层 relay 内部的等待路由：
// reqID 是 relay 自己铸的就交给等着它的调用方，否则原样走既有的回推（零回归）。

const (
	maxInternalDirListPending = 256
	// internalDirListTimeout 是 relay 内部调用方（list_workspaces 现场扫）的等待上限。
	//
	// 🔴 它必须**严格大于** daemon 的响应硬顶 wire.DirListMaxServeMillis：daemon 超窗时会回
	// 一份带 Truncated 的部分结果，relay 比它先放弃就把那份结果扔了，调用方拿到的是「没扫到」。
	// 这条不等式由 TestInternalDirListTimeoutOutlastsDaemonServeCap 守住。
	internalDirListTimeout = 12 * time.Second
)

type internalDirListRouter = targetReplyRouter[wire.DirListResponse]

func newInternalDirListRouter() *internalDirListRouter {
	return newTargetReplyRouter(maxInternalDirListPending, func(v wire.DirListResponse) string { return v.ReqID })
}

// internalDirListReqPrefix 让内部请求的 reqID 一眼可辨（与领队调用的 reqID 同一手法）。
const internalDirListReqPrefix = "kite-scan-"

// scanMachineRepos 向一台机器要它的 git 仓列表。
// 扫不成时**如实说明为什么**（离线 / 超时 / 无权限），绝不把「没扫成」渲染成「这台机器没有仓库」——
// 后者会让智能体据此排掉一台其实可用的机器。
func (a *App) scanMachineRepos(ctx context.Context, owner, machineID string) machineRepoList {
	out := machineRepoList{
		MachineID: machineID, MachineName: a.machineDisplayName(machineID),
		Online: a.hub.DaemonOnline(machineID), Repos: []wire.GitRepoEntry{},
	}
	if !out.Online {
		out.Unavailable = "machine_offline"
		return out
	}
	scope, active, err := a.effectiveScope(owner, machineID)
	if err != nil || !active {
		out.Unavailable = "scope_unavailable"
		return out
	}
	policy, valid := workspacePolicyFromScope(scope)
	if !valid || !a.daemonCanEnforceWorkspacePolicy(machineID, policy) {
		out.Unavailable = "workspace_jail_unavailable"
		return out
	}
	req := wire.DirListRequest{
		ReqID: internalDirListReqPrefix + uuid.NewString(), MachineID: machineID,
		Mode: wire.DirListModeGit, WorkspacePolicy: policy,
	}
	// Prefixes 由 relay 权威覆写，与 web 那条同一口径：受限 scope 只在安全工作区前缀内扫。
	if len(scope.Workspaces) > 0 {
		req.Prefixes = scope.Workspaces
	}
	ch, ok := a.internalDirLists.register(req.ReqID, machineID)
	if !ok {
		out.Unavailable = "scanner_busy"
		return out
	}
	defer a.internalDirLists.cancel(req.ReqID)
	frame, err := wire.NewFrame(wire.TypeDirListRequest, req)
	if err != nil {
		out.Unavailable = "scan_failed"
		return out
	}
	if !a.hub.SendToDaemon(machineID, frame) {
		out.Unavailable = "machine_offline"
		return out
	}
	waitCtx, cancel := context.WithTimeout(ctx, internalDirListTimeout)
	defer cancel()
	select {
	case response := <-ch:
		if response.Error != "" {
			out.Unavailable = "scan_failed"
			return out
		}
		if response.Repos != nil {
			out.Repos = response.Repos
		}
		out.Truncated = response.Truncated
		return out
	case <-waitCtx.Done():
		out.Unavailable = "scan_timeout"
		return out
	}
}
