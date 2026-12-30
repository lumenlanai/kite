package relay

import (
	"context"
	"fmt"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/textx"
	"github.com/lumenlanai/kite/wire"
)

// remote_routing.go —— relay 跨机委派授权闸 + 路由（「打破孤岛」）。
//
// 一台机器的 daemon 发起 remote.*.request（上行，经 handleDaemonFrame 分派到此）→ relay：
//  1. owner 一致强校验（**以连接登记身份为准**，不信 daemon 自报的 originMachineId/originActor）；
//  2. 四粒度授权判定（authz store，SSOT design/crossmachine-authorization.md）；
//  3. 放行 → 记 reqId→发起连接 + 路由请求给目标 daemon + relay 看门狗超时；目标离线 / 超时 → 回诚实 error（不 hang）；
//  4. 撞门（未命中任一预授权）→ 回 op_password_required + 生成单事件待授权（逐条批）；
//  5. 越权（owner 不一致）→ 拒 + 审计「跨机越权尝试」（复用 denyCrossTenant，比照跨租开 shell 最严重级）。
//
// remote.list 只读免门：relay 直接据 registry + owner 应答，不路由到别的 daemon。
// 目标设备负责执行。路由测试通过模拟设备回复来核对转发结果。

// defaultRemoteReqTimeout relay 侧看门狗：目标机在线却迟迟不回 remote.*.response → 回诚实 error 给发起方，
// 并回收 reqId 登记（防 hang / 防内存泄漏）。真执行超时由目标 daemon 侧按命令 timeout 落；此为 relay 兜底。
const defaultRemoteReqTimeout = 2 * time.Minute

// remoteWriteReq 描述一次跨机**写类**调用（exec / agent）的授权 + 路由参数（差异收敛进闭包，主流程复用）。
type remoteWriteReq struct {
	sessionID        string
	externalDispatch func()
	external         *agentCredential
	externalContext  context.Context
	externalReply    func(wire.Frame)
	reqID            string
	originMachine    string
	target           string
	claimedActor     string                                                                      // daemon 自报的发起主体（不可信，仅审计留证）
	action           string                                                                      // wire.RemoteActionExec / RemoteActionAgent
	command          string                                                                      // 命令原文（exec）/ prompt 原文（agent）——②命令规则精确匹配 + 审计摘要
	auditKind        AuditKind                                                                   // AuditRemoteExec / AuditRemoteAgent
	deniedOp         string                                                                      // 越权审计 op（"remote.exec" / "remote.agent"，映射 crossTenantAuditKind）
	respType         wire.Type                                                                   // 响应帧类型（超时构诚实 error 用对的类型）
	targetAgent      string                                                                      // remote.exec="shell"；remote.agent=目标 agent；文件动作留空
	agentScoped      bool                                                                        // true 时必须过 scope.AllowsAgent
	targetPath       string                                                                      // 目标工作目录/文件路径；空回落目标机默认工作区
	pathRelative     bool                                                                        // 文件动作的相对 path 以目标机默认工作区为根
	root             string                                                                      // 请求创建时冻结的根目录（文件动作）：审批 / 登记 / 校验 / 派发共用，批准后不随默认目录变化改投
	forward          func(resolvedAgent string, policy *wire.WorkspacePolicy) (wire.Frame, bool) // 重建注入权威 origin/scope 的请求帧
	reply            func(status, errMsg string)                                                 // 构 + 回投状态/错误响应给发起方
	// snap 是展示快照里由各入口填的那几项（智能体、目录、路径的原值与解析值）；来源、动作与发起方由 dispatchRemoteWrite 补齐。
	snap PendingSnapshot
	// parkDeadline 是这次调用等审批的固定截止时间（[汇流 DC-5b · V2-2]）：第一次 park 时定下，重跑时带着走，不续期。
	parkDeadline time.Time
}

// handleRemoteExecRequest 处理跨机 shell 命令请求。originMachine = 认证连接机（权威）。
func (a *App) handleRemoteExecRequest(originMachine string, f wire.Frame) {
	var req wire.RemoteExecRequest
	if f.Decode(&req) != nil {
		return
	}
	// 没说目录：此刻就定下目标机的默认目录，scope 校验与下发的 Workdir 用同一个值；显式目录不动。
	rawWorkdir := req.Workdir
	// 目标编号若是已被合并掉的旧电脑，先换成新电脑：别名解析在一切校验（含默认目录）之前。
	requestedTarget := req.TargetMachineID
	var routed bool
	req.TargetMachineID, routed = a.resolveTargetAliasFor(originMachine, requestedTarget)
	resolvedID := ""
	if routed {
		resolvedID = req.TargetMachineID
	}
	req.Workdir = a.withDefaultWorkspace(req.TargetMachineID, req.Workdir)
	a.dispatchRemoteWrite(remoteWriteReq{
		snap:          PendingSnapshot{Workdir: snapOf(rawWorkdir), ResolvedWorkdir: snapOf(req.Workdir)},
		reqID:         req.ReqID,
		sessionID:     req.SessionID,
		originMachine: originMachine,
		target:        req.TargetMachineID,
		claimedActor:  req.OriginActor,
		action:        wire.RemoteActionExec,
		command:       req.Command,
		auditKind:     AuditRemoteExec,
		deniedOp:      "remote.exec",
		respType:      wire.TypeRemoteExecResponse,
		targetAgent:   wire.SessionKindShell,
		agentScoped:   true,
		targetPath:    req.Workdir,
		forward: func(_ string, policy *wire.WorkspacePolicy) (wire.Frame, bool) {
			out := req
			out.OriginMachineID = originMachine // 权威覆盖 daemon 自报
			out.WorkspacePolicy = policy
			ff, e := wire.NewFrame(wire.TypeRemoteExecRequest, out)
			return ff, e == nil
		},
		reply: func(status, errMsg string) {
			a.sendRemoteToOrigin(originMachine, wire.TypeRemoteExecResponse, wire.RemoteExecResponse{
				ReqID: req.ReqID, OriginMachineID: originMachine, TargetMachineID: requestedTarget, ResolvedMachineID: resolvedID,
				Status: status, Error: errMsg, ExitCode: -1,
			})
		},
	})
}

// handleRemoteAgentRequest 处理跨机 agent 委派请求。
func (a *App) handleRemoteAgentRequest(originMachine string, f wire.Frame) {
	var req wire.RemoteAgentRequest
	if f.Decode(&req) != nil {
		return
	}
	// 子进程凭据只能由 relay 自己填。来自 daemon 的 remote_agent 请求不得夹带任何环境变量。
	req.EphemeralEnv = nil
	// 权限档与工具档只由 relay 决定：这条入口带进来的一律清空，正常委派从不带这两项。
	req.PermissionMode, req.ToolProfile = "", ""
	rawWorkdir := req.Workdir
	req.TargetMachineID, _ = a.resolveTargetAliasFor(originMachine, req.TargetMachineID)
	req.Workdir = a.withDefaultWorkspace(req.TargetMachineID, req.Workdir)
	a.dispatchRemoteWrite(remoteWriteReq{
		snap:          PendingSnapshot{Agent: snapOf(req.Agent), Workdir: snapOf(rawWorkdir), ResolvedWorkdir: snapOf(req.Workdir)},
		reqID:         req.ReqID,
		sessionID:     req.SessionID,
		originMachine: originMachine,
		target:        req.TargetMachineID,
		claimedActor:  req.OriginActor,
		action:        wire.RemoteActionAgent,
		command:       req.Prompt,
		auditKind:     AuditRemoteAgent,
		deniedOp:      "remote.agent",
		respType:      wire.TypeRemoteAgentResponse,
		targetAgent:   req.Agent,
		agentScoped:   true,
		targetPath:    req.Workdir,
		forward: func(resolvedAgent string, policy *wire.WorkspacePolicy) (wire.Frame, bool) {
			out := req
			out.OriginMachineID = originMachine
			out.WorkspacePolicy = policy
			if out.Agent == "" {
				out.Agent = resolvedAgent
			}
			ff, e := wire.NewFrame(wire.TypeRemoteAgentRequest, out)
			return ff, e == nil
		},
		reply: func(status, errMsg string) {
			a.sendRemoteToOrigin(originMachine, wire.TypeRemoteAgentResponse, wire.RemoteAgentResponse{
				ReqID: req.ReqID, OriginMachineID: originMachine, TargetMachineID: req.TargetMachineID,
				Status: status, Error: errMsg,
			})
		},
	})
}

func portableAbsolutePath(value string) bool {
	_, ok := cleanPortableWorkspacePath(value)
	return ok
}

// resolvePortableWorkspacePath resolves a request against the registry default without using the
// relay host's filepath rules. The returned spelling is lexical-cleaned for Unix, drive-letter and
// UNC paths; traversal is therefore checked against the effective scope after dot segments vanish.
func resolvePortableWorkspacePath(base, requested string, pathRelative bool) (string, bool) {
	requested = strings.TrimSpace(requested)
	if requested == "" {
		return cleanPortableWorkspacePath(base)
	}
	if !pathRelative || portableAbsolutePath(requested) {
		return cleanPortableWorkspacePath(requested)
	}
	rel := strings.ReplaceAll(requested, "\\", "/")
	// Drive-relative paths are ambiguous and must not be interpreted beneath a default root.
	if len(rel) >= 2 && rel[1] == ':' {
		return "", false
	}
	cleanBase, ok := cleanPortableWorkspacePath(base)
	if !ok {
		return "", false
	}
	return cleanPortableWorkspacePath(strings.TrimRight(cleanBase, "/") + "/" + strings.TrimLeft(rel, "/"))
}

// remoteTargetWithinEffectiveScope is the token-scope barrier shared by console
// delegation and daemon-originated remote writes. Cross-machine grants authorize
// *who* may ask; they never widen the target credential's agent/workspace jail.
//
// base 是相对路径与空路径的根：请求创建时已冻结的目录；为空才取该机此刻的默认目录。审批要等人，
// 等待期间默认目录可能被改——凡是跨过审批的请求都必须带着冻结值来，绝不静默改投新目录。
func (a *App) remoteTargetWithinEffectiveScope(actor, target, agent, requestedPath, base string,
	agentScoped, pathRelative bool,
) (resolvedAgent string, policy *wire.WorkspacePolicy, allowed bool, err error) {
	scope, active, err := a.effectiveScope(actor, target)
	if err != nil || !active {
		return "", nil, false, err
	}
	policy, validPolicy := workspacePolicyFromScope(scope)
	if !validPolicy {
		return "", policy, false, nil
	}
	if agentScoped {
		resolvedAgent = strings.TrimSpace(agent)
		if resolvedAgent == "" {
			resolvedAgent = strings.TrimSpace(scope.DefaultAgent)
		}
		if resolvedAgent == wire.SessionKindShell {
			owner, err := a.ownsMachineStrictChecked(actor, target)
			if err != nil {
				return resolvedAgent, policy, false, err
			}
			if !owner || isDevEscapeActor(actor) {
				return resolvedAgent, policy, false, remoteShellDenial("shell_owner_only")
			}
			if m, ok := a.registry.Get(target); ok && m.ShellEnabled != nil && !*m.ShellEnabled {
				return resolvedAgent, policy, false, remoteShellDenial("shell_disabled")
			}
			if !scope.AgentShellAllowed() {
				return resolvedAgent, policy, false, remoteShellDenial("agent_shell_not_allowed")
			}
		} else if (resolvedAgent == "" && len(scope.Agents) > 0) ||
			(resolvedAgent != "" && !scope.AllowsAgent(resolvedAgent)) {
			return resolvedAgent, policy, false, nil
		}
	}
	_, registered := a.registry.Get(target)
	if !registered {
		return resolvedAgent, policy, false, nil
	}
	if strings.TrimSpace(base) == "" {
		base = a.defaultWorkspaceFor(target)
	}
	if policy.AllowedRoots == nil {
		workspace := strings.TrimSpace(requestedPath)
		if workspace == "" {
			workspace = strings.TrimSpace(base)
		}
		if workspace == "" || strings.ContainsAny(workspace, "\x00\r\n") {
			return resolvedAgent, policy, false, nil
		}
		return resolvedAgent, policy, true, nil
	}
	workspace, validWorkspace := resolvePortableWorkspacePath(base, requestedPath, pathRelative)
	if !validWorkspace {
		return resolvedAgent, policy, false, nil
	}
	if !scope.AllowsWorkspace(workspace) {
		return resolvedAgent, policy, false, nil
	}
	return resolvedAgent, policy, true, nil
}

type remoteShellDenial string

func (d remoteShellDenial) Error() string { return string(d) }

func (a *App) replyRemoteShellDenial(w remoteWriteReq, err error) bool {
	denial, ok := err.(remoteShellDenial)
	if !ok {
		return false
	}
	a.auditRemote(w.auditKind, w.originMachine, w.claimedActor, w.target, w.action, w.command,
		wire.RemoteStatusDenied, denial.Error())
	w.reply(wire.RemoteStatusDenied, denial.Error())
	return true
}

// pendingSnapshotOf 补齐展示快照的来源、发起方（[汇流 DC-5b · V2-3]）。只在首次创建事件时被冻结。
func (a *App) pendingSnapshotOf(w remoteWriteReq) PendingSnapshot {
	snap := w.snap
	if w.external != nil {
		snap.Source, snap.Asker = pendingSourceMCP, w.external.Name
	} else {
		snap.Source, snap.Asker, snap.AskerSelfClaimed = pendingSourceDaemon, w.claimedActor, true
	}
	return snap
}

// dispatchRemoteWrite 跑一次跨机写类调用的授权闸 + 路由（exec / agent 共用）。
// remoteSessionAllowed binds new daemon frames to a session on that connection.
// Ordinary sessions retain their existing execution rights after ending; file slots separately require running state.
// Older daemons omit sessionId; only they retain legacy machine authorization.
func (a *App) remoteSessionAllowed(machine, sessionID string) bool {
	if sessionID == "" {
		m, ok := a.registry.Get(machine)
		return ok && !versionAtLeast(m.DaemonVersion, "0.23.0")
	}
	session, ok := a.sessions.Get(sessionID)
	return ok && session.MachineID == machine && session.ActionRole != wire.ActionRoleWorker
}

func (a *App) remoteFileSessionAllowed(machine, sessionID string) bool {
	session, ok := a.sessions.Get(sessionID)
	return ok && session.Running && a.remoteSessionAllowed(machine, sessionID)
}

// externalToolName uses the same tool names as the external MCP entry points.
func (w remoteWriteReq) externalToolName() string {
	switch w.action {
	case wire.RemoteActionExec:
		return "kite_run_remote_shell"
	case wire.RemoteActionAgent:
		return "kite_run_remote_agent"
	case wire.RemoteActionFileRead:
		return "kite_read_remote_file"
	case wire.RemoteActionFilePut:
		return "kite_put_remote_file"
	}
	return ""
}

func (a *App) dispatchRemoteWrite(w remoteWriteReq) {
	sessionAllowed := a.remoteSessionAllowed(w.originMachine, w.sessionID)
	if w.action == wire.RemoteActionFilePut || w.action == wire.RemoteActionFileRead {
		sessionAllowed = a.remoteFileSessionAllowed(w.originMachine, w.sessionID)
	}
	if w.external == nil && !sessionAllowed {
		w.reply(wire.RemoteStatusDenied, "session_access_denied")
		return
	}

	if w.reqID == "" {
		a.log.Warn("relay: 跨机请求缺 reqId，丢弃", zap.String("origin", w.originMachine))
		return
	}
	// ① 停止 / 重启云鸢接入程序的远程命令一律拒绝：这类操作只能走
	// preview_machine_restart / restart_machine，或由用户在那台电脑上本人处理。
	if w.action == wire.RemoteActionExec && isDaemonControlCommand(w.command, nil) {
		a.auditRemote(w.auditKind, w.originMachine, w.claimedActor, w.target, w.action, w.command,
			wire.RemoteStatusDenied, "daemon_control_refused")
		w.reply(wire.RemoteStatusDenied, "daemon_control_refused")
		return
	}
	// ① owner 一致强校验（以连接登记身份为准）：origin / target 属同一 owner 才继续。
	var owner string
	var match bool
	var ownerErr error
	if w.external != nil {
		if w.externalContext.Err() != nil {
			return
		}
		current := *w.external
		// Hub credentials exist only for this already-verified request, not in agent_credentials.
		if current.Source != "lumenlanmcp" {
			var err error
			current, err = a.agentAuth.changeCredential(w.externalContext, current.ID, current.Owner, false, func(c *agentCredential) error { return nil })
			if err != nil || current.Revoked || !a.agentAuth.now().Before(current.ExpiresAt) {
				w.reply(wire.RemoteStatusDenied, "credential_denied")
				return
			}
		}
		if !agentToolAllowed(current, w.externalToolName()) || !a.agentMachineAllowed(current, w.target) {
			w.reply(wire.RemoteStatusDenied, "credential_denied")
			return
		}
		owner, match = current.Owner, true
	} else {
		owner, match, ownerErr = a.sameOwner(w.originMachine, w.target)
	}
	if ownerErr != nil {
		w.reply(wire.RemoteStatusError, "machine ownership temporarily unavailable")
		return
	}
	if !match {
		// 跨机越权：拒 + 审计「越权尝试」+ 通知受害 owner + 计数（复用 denyCrossTenant，比照跨租开 shell 最严重级）。
		a.denyCrossTenant(a.remoteActor(w.originMachine), w.target, "", w.deniedOp)
		if w.action == wire.RemoteActionExec {
			w.reply(wire.RemoteStatusDenied, "shell_owner_only")
			return
		}
		w.reply(wire.RemoteStatusDenied, "cross-machine owner mismatch")
		return
	}
	// ①'' 设备类型闸（· S2-14）：环境机 / 生产机不用来派活。跨机委派一个智能体（run_remote_agent，
	// 含 daemon 侧 remote_initiate 转来的）会在目标机上起一个无头智能体，等于派活，要拦；
	// 跨机 shell / 文件读写是运维动作，不看类型。放在 owner 校验之后，别的账号探不到某台电脑的用途。
	if w.action == wire.RemoteActionAgent {
		if code, msg := a.denyMachinePurpose(a.remoteActor(w.originMachine), w.target); code != "" {
			w.reply(wire.RemoteStatusDenied, code+": "+msg)
			return
		}
	}
	// 跨机控制与会话输入分别检查准入；已授权的机器操作也须通过目标 owner 的跨机门禁。
	if d := a.gateProvider().Check(context.Background(), ext.GateRemoteControl, owner, "", ""); d != nil {
		a.auditRemote(w.auditKind, w.originMachine, w.claimedActor, w.target, w.action, w.command,
			wire.RemoteStatusDenied, d.AuditDetail)
		w.reply(wire.RemoteStatusDenied, d.Message)
		return
	}
	_, policy, scopeAllowed, scopeErr := a.remoteTargetWithinEffectiveScope(
		owner, w.target, w.targetAgent, w.targetPath, w.root, w.agentScoped, w.pathRelative,
	)
	if scopeErr != nil {
		if a.replyRemoteShellDenial(w, scopeErr) {
			return
		}
		a.auditRemote(w.auditKind, w.originMachine, w.claimedActor, w.target, w.action, w.command,
			wire.RemoteStatusError, "target scope unavailable")
		w.reply(wire.RemoteStatusError, "target machine scope temporarily unavailable")
		return
	}
	if !scopeAllowed {
		a.auditRemote(w.auditKind, w.originMachine, w.claimedActor, w.target, w.action, w.command,
			wire.RemoteStatusDenied, "target credential scope denied")
		w.reply(wire.RemoteStatusDenied, "target machine credential does not allow this agent or workspace")
		return
	}
	if !a.daemonCanEnforceWorkspacePolicy(w.target, policy) {
		a.auditRemote(w.auditKind, w.originMachine, w.claimedActor, w.target, w.action, w.command,
			wire.RemoteStatusDenied, "target daemon lacks canonical workspace jail")
		w.reply(wire.RemoteStatusDenied, "target daemon must be upgraded before restricted workspace actions")
		return
	}
	// ② 四粒度授权判定：命中 ②③④ / 一次性 grant 任一 → 放行；均未命中 → 撞门 + 单事件待授权。
	authzReq := CrossMachineReq{
		Owner: owner, OriginMachine: w.originMachine, TargetMachine: w.target, Action: w.action, Command: w.command,
	}
	decided := a.crossAuthz.DecidePark(authzReq, a.pendingSnapshotOf(w))
	if decided.Decision != CrossAllow {
		pending := decided.Pending
		a.auditRemote(w.auditKind, w.originMachine, w.claimedActor, w.target, w.action, w.command,
			wire.RemoteStatusOpPasswordRequired, "parked awaiting approval")
		// 只在首次创建事件时提示用户（[汇流 DC-5b]）：复用已有事件不再推红点帧、不再建通知、不再外发 webhook。
		if decided.Fresh && pending != nil {
			// 红点推送：撞门生成待授权事件 → 定向推给发起 owner 的在线 web（授权中心红点 +1）。
			// 三段式红线：WS 仅加速，真计数以 REST GET /v1/authz/pending 为准（web 重连 refetch 纠偏）。
			a.pushAuthzPending(owner, pending)
			// 「等你决定」里的卡与站内通知（[汇流 DC-5b]）。
			a.onAccessPendingCreated(owner, accessCommandRef(pending.ID))
			// 外发扇出：除站内红点，再出站推到 owner 配的群机器人 webhook（异步、失败仅 warn，
			// 不阻断本授权流程）。带上下文 + 深链回控制台过操作密码门批——不做群内一键批。
			a.notifyChannels.DispatchAuthzPending(owner, pending)
		}
		// 真异步 park-等审批：**不再秒回 op_password_required 让 agent 当失败**——挂起本次请求、
		// 限时等审批（发起 daemon 的 awaitRemoteResponse 继续阻塞）。批准→重跑本闸放行；拒绝→回 rejected 终态；
		// 超时→回 op_password_required（可重试）。见 remote_park.go。
		var pendingID string
		if pending != nil {
			pendingID = pending.ID
		}
		if a.parkAfterDecideHook != nil {
			a.parkAfterDecideHook(w.reqID)
		}
		a.parkRemoteWrite(w, authzReq, pendingID, decided.Epoch)
		return
	}
	// ③ 放行：目标机在线才路由；离线 → 诚实 error（不 hang）。
	if !a.hub.DaemonOnline(w.target) {
		a.auditRemote(w.auditKind, w.originMachine, w.claimedActor, w.target, w.action, w.command,
			wire.RemoteStatusError, "target offline")
		// 委派任务记录旁路：一次失败的跨机委派也记为一等任务（终态 failed），控制台可见。
		a.recordDelegation(owner, DelegationOriginAgent, w.originMachine, w.target, "", w.action,
			DelegationModeQuick, w.command, "", DelegationFailed)
		w.reply(wire.RemoteStatusError, "target machine offline")
		return
	}
	if w.externalDispatch != nil {
		w.externalDispatch()
		return
	}
	originConn, ok := a.hub.DaemonConn(w.originMachine)
	if !ok && w.external == nil {
		return // 发起连接已不在册（竞态断开）→ 无处回投，丢弃
	}
	// 派发前最终复核：发起方与目标的机器 stripe 去重排序后一次取全，锁内再确认发起方的连接身份、
	// 会话归属、凭据未吊销和两机同账号，然后才入队。park 唤醒后的重跑与所有异步路径都走到这里。
	if hook := admissionLockHook; hook != nil {
		hook(w.target)
	}
	unlockTarget := a.lockMachineLifecycles([]string{w.originMachine, w.target})
	defer unlockTarget()
	if !a.remoteOriginStillValid(w, originConn) {
		a.auditRemote(w.auditKind, w.originMachine, w.claimedActor, w.target, w.action, w.command,
			wire.RemoteStatusDenied, "origin changed before dispatch")
		w.reply(wire.RemoteStatusDenied, "origin_changed")
		return
	}
	// 设备用途在下发前、同一把锁里再复核一次：保存用途持同一把锁，过了前面那道闸之后才被收紧的用途在这里拦住。
	if w.action == wire.RemoteActionAgent {
		if code, msg := a.denyMachinePurpose(a.remoteActor(w.originMachine), w.target); code != "" {
			w.reply(wire.RemoteStatusDenied, code+": "+msg)
			return
		}
	}
	resolvedAgent, policy, scopeAllowed, scopeErr := a.remoteTargetWithinEffectiveScope(
		owner, w.target, w.targetAgent, w.targetPath, w.root, w.agentScoped, w.pathRelative,
	)
	if scopeErr != nil {
		if a.replyRemoteShellDenial(w, scopeErr) {
			return
		}
		a.auditRemote(w.auditKind, w.originMachine, w.claimedActor, w.target, w.action, w.command,
			wire.RemoteStatusError, "target scope changed or became unavailable before dispatch")
		w.reply(wire.RemoteStatusError, "target machine scope temporarily unavailable")
		return
	}
	if !scopeAllowed {
		a.auditRemote(w.auditKind, w.originMachine, w.claimedActor, w.target, w.action, w.command,
			wire.RemoteStatusDenied, "target credential scope changed before dispatch")
		w.reply(wire.RemoteStatusDenied, "target machine credential no longer allows this agent or workspace")
		return
	}
	if w.action == wire.RemoteActionAgent {
		if code := a.checkAgentLaunch(owner, w.target, resolvedAgent, true, true); code != "" {
			w.reply(wire.RemoteStatusDenied, code)
			return
		}
	}
	if !a.daemonCanEnforceWorkspacePolicy(w.target, policy) {
		a.auditRemote(w.auditKind, w.originMachine, w.claimedActor, w.target, w.action, w.command,
			wire.RemoteStatusDenied, "target daemon lost canonical workspace jail capability before dispatch")
		w.reply(wire.RemoteStatusDenied, "target daemon must be upgraded before restricted workspace actions")
		return
	}
	// 记 reqId→发起连接（回投 + 看门狗），再路由请求给目标 daemon。
	a.remoteReqs.record(w.reqID, remoteReqOrigin{
		external: w.externalReply, conn: originConn, originMachine: w.originMachine, owner: owner, originActor: w.claimedActor,
		targetMachine: w.target, action: w.action, command: w.command, respType: w.respType,
	})
	ff, fok := w.forward(resolvedAgent, policy)
	if !fok {
		a.remoteReqs.consume(w.reqID)
		w.reply(wire.RemoteStatusError, "relay encode error")
		return
	}
	var shellWatchdog time.Duration
	if w.action == wire.RemoteActionExec {
		var err error
		shellWatchdog, err = a.remoteShellDispatchTimeout(w.target, ff)
		if err != nil {
			a.remoteReqs.consume(w.reqID)
			w.reply(wire.RemoteStatusError, err.Error())
			a.auditRemote(w.auditKind, w.originMachine, w.claimedActor, w.target, w.action, w.command, wire.RemoteStatusError, "unsupported shell timeout")
			return
		}
	}
	a.auditRemote(w.auditKind, w.originMachine, w.claimedActor, w.target, w.action, w.command, "dispatched", "")
	if err := a.hub.SendToDaemonChecked(w.target, ff); err != nil {
		a.remoteReqs.consume(w.reqID)
		w.reply(wire.RemoteStatusError, err.Error())
		return
	}
	if w.action == wire.RemoteActionFilePut || w.action == wire.RemoteActionFileRead {
		a.scheduleRemoteTimeoutAfter(w.reqID, wire.FileTransferTimeout+wire.FileTransferReplySlack)
	} else if w.action == wire.RemoteActionExec {
		a.scheduleRemoteTimeoutAfter(w.reqID, shellWatchdog)
	} else {
		a.scheduleRemoteTimeout(w.reqID)
	}
	// 委派任务记录旁路：已放行 + 已路由 → 记为一等任务（running），reqId 关联供回投更新终态。
	a.recordDelegation(owner, DelegationOriginAgent, w.originMachine, w.target, "", w.action,
		DelegationModeQuick, w.command, w.reqID, DelegationRunning)
}

// handleRemoteResponse 处理目标机回投的 remote.exec/agent.response：
// 据 reqId 取发起来源（未登记 → 诚实丢弃，绝不广播）+ 复核回投者 = 当初被路由的目标机 + 定向回投发起连接 + 审计完成态。
func (a *App) handleRemoteResponse(responder string, f wire.Frame) {
	var meta struct {
		ReqID  string `json:"reqId"`
		Status string `json:"status"`
		Result string `json:"result"` // remote_agent 最终结果文本（委派任务记录用）
		Stdout string `json:"stdout"` // remote_exec 输出（委派任务记录用）
		Size   int64  `json:"size"`   // 跨机文件 read 回投的传输字节（RemoteFileReadResponse.Size）
		Error  string `json:"error"`
	}
	if f.Decode(&meta) != nil || meta.ReqID == "" {
		return
	}
	// 原子取项 + 回投者身份复核：只有当初被路由的目标机可回投该 reqId（未登记 / 回投者不符 / 已被超时消费 →
	// 诚实丢弃，绝不广播、绝不因冒名者而误删发起方的合法在途请求）。
	o, ok := a.remoteReqs.consumeResponse(meta.ReqID, responder)
	if !ok {
		a.log.Debug("relay: 跨机响应未登记 / 回投者不符 / 已超时，丢弃（不回退广播）",
			zap.String("responder", responder), zap.String("reqId", meta.ReqID))
		return
	}
	// OSS 跨机文件 read 计入发起机 owner 的计费账（字节在回投的 RemoteFileReadResponse.Size；
	// 大字节走 target daemon↔OSS 直连不过 relay，无 session 维度）。仅成功读回才计。owner 空（无主）由 RecordDaily 守门。
	if f.Type == wire.TypeRemoteFileReadResponse && meta.Status == wire.RemoteStatusOK && meta.Size > 0 {
		a.recordOSSTraffic(o.owner, meta.Size)
	}
	// 定向回投发起连接（发起 daemon 已断 / 重连不在册 → 诚实丢弃）。
	out := f
	out.MachineID = o.originMachine
	if o.external != nil {
		o.external(out)
	} else {
		a.hub.sendToDaemonConn(o.conn, out)
	}
	// 完成态审计（最终结果状态）。
	result := meta.Status
	if result == "" {
		result = wire.RemoteStatusOK
	}
	a.auditRemote(remoteAuditKind(o.action), o.originMachine, o.originActor, o.targetMachine, o.action, o.command, result, "completed")
	// 委派任务记录旁路：据 reqId 更新终态 + 结果（result 优先 remote_agent 结果、回落 stdout）。
	resultText := meta.Result
	if resultText == "" {
		resultText = meta.Stdout
	}
	a.completeDelegation(meta.ReqID, mapRemoteStatusToDelegation(result), resultText, meta.Error)
}

// handleRemoteListRequest 处理「列自有机群」请求（只读免门）：relay 直接据 registry + owner 应答。
func (a *App) handleRemoteListRequest(originMachine string, f wire.Frame) {
	var req wire.RemoteListRequest
	if f.Decode(&req) != nil || req.ReqID == "" {
		return
	}
	owner, _, err := lookupMachineOwner(a.authn, originMachine) // confirmed 无主 → ""
	if err != nil {
		a.sendRemoteToOrigin(originMachine, wire.TypeRemoteListResponse, wire.RemoteListResponse{
			ReqID: req.ReqID, Error: "machine ownership temporarily unavailable",
		})
		return
	}
	var machines []wire.RemoteMachineInfo
	for _, m := range a.registry.List() {
		mo, _, ownerErr := lookupMachineOwner(a.authn, m.ID)
		if ownerErr != nil {
			a.sendRemoteToOrigin(originMachine, wire.TypeRemoteListResponse, wire.RemoteListResponse{
				ReqID: req.ReqID, Error: "machine ownership temporarily unavailable",
			})
			return
		}
		if mo != owner {
			continue // 只列同 owner（含无主==无主），绝不跨 owner 泄露机群
		}
		info := wire.RemoteMachineInfo{
			MachineID: m.ID, Hostname: m.Hostname, DisplayName: m.DisplayName,
			Online: m.Online, Agents: agentNames(m.Agents), CustomAgentsRev: m.CustomAgentsRev,
			UpdateWaitingFor: m.UpdateWaitingFor,
			LegacyData:       m.LegacyData,
		}
		for _, agent := range m.Agents {
			info.AgentDetails = append(info.AgentDetails, wire.AgentInfo{
				Name: agent.Name, Vendor: agent.Vendor, Installed: agent.Installed,
				Caps: agent.Caps, Tier: agent.Tier, Custom: agent.Custom,
			})
		}
		info.Purposes, info.Dispatchable = a.remoteMachinePurposes(m.ID)
		if m.Online && m.Metrics != nil {
			info.FileDescriptors = validDescriptorUsage(m.Metrics.FileDescriptors)
		}
		mm := m
		if target := a.manualPendingTargetFor(&mm); target != "" {
			info.UpgradePendingTarget = target
			info.UpgradeWaitingSessions, info.UpgradeWaitingKnown = upgradeWaitingCount(m)
		}
		machines = append(machines, info)
	}
	a.auditRemote(AuditRemoteList, originMachine, req.OriginActor, "", wire.RemoteActionList, "",
		wire.RemoteStatusOK, fmt.Sprintf("list devices: %d machines", len(machines)))
	a.sendRemoteToOrigin(originMachine, wire.TypeRemoteListResponse, wire.RemoteListResponse{
		ReqID: req.ReqID, Machines: machines, Kite: new(a.kiteVersion()),
	})
}

// scheduleRemoteTimeout relay 侧看门狗：超时仍未收到目标响应 → 回诚实 error 给发起方 + 回收登记（不 hang / 不泄漏）。
// 与 handleRemoteResponse 竞争由 remoteReqs.consume 的锁裁定：响应先到已 consume，则本闭包 consume 落空 → no-op。
func (a *App) scheduleRemoteTimeout(reqID string) {
	d := a.remoteReqTimeout
	if d <= 0 {
		d = defaultRemoteReqTimeout
	}
	a.scheduleRemoteTimeoutAfter(reqID, d)
}

func (a *App) scheduleRemoteTimeoutAfter(reqID string, d time.Duration) {
	if d <= 0 || d > wire.RemoteShellMaxTimeout+wire.RemoteShellReplySlack {
		d = defaultRemoteReqTimeout
	}
	time.AfterFunc(d, func() {
		o, ok := a.remoteReqs.consume(reqID)
		if !ok {
			return // 响应已先到 → 无操作
		}
		if ef, eok := buildRemoteErrorResp(reqID, o, wire.RemoteStatusError, "timeout waiting for target machine"); eok {
			if o.external != nil {
				o.external(ef)
			} else {
				a.hub.sendToDaemonConn(o.conn, ef)
			}
		}
		a.auditRemote(remoteAuditKind(o.action), o.originMachine, o.originActor, o.targetMachine, o.action, o.command,
			wire.RemoteStatusError, "timeout")
		// 委派任务记录旁路：看门狗超时 → 该任务终态 failed。
		a.completeDelegation(reqID, DelegationFailed, "", "timeout waiting for target machine")
		// A timed-out agent request may still be running on the daemon. Cancel every
		// console-originated agent process before its direct claim is considered free.
		if o.console && o.action == wire.RemoteActionAgent {
			if f, err := wire.NewFrame(wire.TypeRemoteAgentCancel, wire.RemoteAgentCancel{ReqID: reqID}); err == nil {
				a.hub.SendToDaemon(o.targetMachine, f)
			}
		}
	})
}

// sameOwner 报告 origin / target 两机是否属**同一** owner（以 authn.OwnerOf 为准，即连接登记身份）。
// 返回 (owner, match)：match=false 即跨机越权（不同 owner、或一有主一无主、或 target 未知）。
// 双方均无主（""=="")视作同 owner ""（dev / bootstrap；写类仍走 Decide → 无规则 → 撞门，不放行）。
func (a *App) sameOwner(origin, target string) (string, bool, error) {
	oOwner, _, err := lookupMachineOwner(a.authn, origin)
	if err != nil {
		return "", false, err
	}
	tOwner, _, err := lookupMachineOwner(a.authn, target)
	if err != nil {
		return "", false, err
	}
	return oOwner, oOwner == tOwner, nil
}

// remoteActor 返回跨机审计的权威发起主体：origin 机 owner（account）；无主机回落 "daemon:<machineID>"。
// **绝不用 daemon 自报的 originActor**——那是不可信输入，仅作 claimed 值入 Detail 留证。
func (a *App) remoteActor(machine string) string {
	if strings.HasPrefix(machine, "ac_") && a.agentAuth != nil {
		var owner string
		if a.agentAuth.db != nil {
			owner = a.agentAuth.credentialOwnerCA1(context.Background(), machine)
		} else {
			a.agentAuth.mu.Lock()
			owner = a.agentAuth.credentials[machine].Owner
			a.agentAuth.mu.Unlock()
		}
		if owner != "" {
			return owner
		}
	}
	if owner, ok, err := lookupMachineOwner(a.authn, machine); err == nil && ok && owner != "" {
		return owner
	}
	return "daemon:" + machine
}

// auditRemote 落一条跨机调用审计（含放行 / 撞门 / 离线 / 超时 / 完成；越权走 denyCrossTenant 另路）。
// 字段完整：Actor=权威 origin owner、MachineID=目标机（list 用发起机）、Target=动作、Detail=origin/claimed/命令摘要、Result=结果状态。
func (a *App) auditRemote(kind AuditKind, originMachine, claimedActor, targetMachine, action, command, result, note string) {
	machineForAudit := targetMachine
	if machineForAudit == "" {
		machineForAudit = originMachine
	}
	detail := fmt.Sprintf("origin=%s claimed=%s", originMachine, claimedActor)
	if command != "" {
		detail += " cmd=" + command
	}
	if note != "" {
		detail += " | " + note
	}
	a.audit.Log(AuditEntry{
		Kind: kind, MachineID: machineForAudit, Actor: a.remoteActor(originMachine),
		Target: action, Result: result, Detail: textx.TruncForAudit(detail),
	})
}

// sendRemoteToOrigin 构一帧并定向回投发起机当前登记的 daemon 连接（不在线 → 诚实丢弃）。
func (a *App) sendRemoteToOrigin(originMachine string, typ wire.Type, payload any) {
	ff, err := wire.NewFrame(typ, payload)
	if err != nil {
		return
	}
	ff.MachineID = originMachine
	if conn, ok := a.hub.DaemonConn(originMachine); ok {
		a.hub.sendToDaemonConn(conn, ff)
	}
}

// buildRemoteErrorResp 据登记的响应帧类型构一条诚实 error 响应（超时看门狗用）。
func buildRemoteErrorResp(reqID string, o remoteReqOrigin, status, errMsg string) (wire.Frame, bool) {
	switch o.respType {
	case wire.TypeRemoteExecResponse:
		ff, e := wire.NewFrame(wire.TypeRemoteExecResponse, wire.RemoteExecResponse{
			ReqID: reqID, OriginMachineID: o.originMachine, TargetMachineID: o.targetMachine, Status: status, Error: errMsg, ExitCode: -1,
		})
		return ff, e == nil
	case wire.TypeRemoteAgentResponse:
		ff, e := wire.NewFrame(wire.TypeRemoteAgentResponse, wire.RemoteAgentResponse{
			ReqID: reqID, OriginMachineID: o.originMachine, TargetMachineID: o.targetMachine,
			Status: status, Error: errMsg, ErrorCode: wire.RemoteAgentErrorTimeout,
		})
		return ff, e == nil
	case wire.TypeRemoteFilePutResponse:
		// 跨机文件传输超时同样构诚实 error（command 位登记的是路径，回带进 Path）。
		ff, e := wire.NewFrame(wire.TypeRemoteFilePutResponse, wire.RemoteFilePutResponse{
			ReqID: reqID, OriginMachineID: o.originMachine, TargetMachineID: o.targetMachine,
			Status: status, Path: o.command, Error: errMsg,
		})
		return ff, e == nil
	case wire.TypeRemoteFileReadResponse:
		ff, e := wire.NewFrame(wire.TypeRemoteFileReadResponse, wire.RemoteFileReadResponse{
			ReqID: reqID, OriginMachineID: o.originMachine, TargetMachineID: o.targetMachine, Status: status, Error: errMsg,
		})
		return ff, e == nil
	}
	return wire.Frame{}, false
}

// remoteAuditKind 把跨机动作映射到审计 kind（超时 / 完成审计用）。
func remoteAuditKind(action string) AuditKind {
	switch action {
	case wire.RemoteActionExec:
		return AuditRemoteExec
	case wire.RemoteActionAgent:
		return AuditRemoteAgent
	case wire.RemoteActionFilePut:
		return AuditRemoteFilePut
	case wire.RemoteActionFileRead:
		return AuditRemoteFileRead
	default:
		return AuditRemoteList
	}
}

// agentNames 抽出机器可见 agent 名列表（remote.list 应答用）。
func agentNames(agents []AgentInfo) []string {
	out := make([]string, 0, len(agents))
	for _, ag := range agents {
		out = append(out, ag.Name)
	}
	return out
}
