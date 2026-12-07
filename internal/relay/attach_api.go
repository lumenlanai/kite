package relay

import (
	"context"
	"time"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/wire"
)

// attach_api.go —— 「接入其他机」接管会话 HTTP API。
//
// 控制面走 HTTP（复用 guardedFetch + requireOpPassword 操作密码门 + owner 强校验 + 审计），镜像面复用既有
// term.output/term.input（观察路 = 起真 shell/agent PTY 会话 + PiP 只读镜像）。信任 = **kite 执行授权**
// （接入即授权、自动放行、全程审计、可随时收回），非 vendor「trust this folder」信任门。
//
// 端点：
//   - POST   /v1/attach/open              建立接入（过操作密码门；自有机装 blanket grant 自动放行，分享机禁裸 shell）
//   - POST   /v1/attach/:id/session       observe 路回绑镜像会话 id（供 input 门控）
//   - POST   /v1/attach/:id/control       接手 / 交还（控制权转移）
//   - DELETE /v1/attach/:id               断开收回（撤 grant + 杀镜像 + 审计）
//   - GET    /v1/attach                   列本人在途接入
//   - GET    /v1/attach/requests          列待审批 agent 接入请求（[R6]）
//   - POST   /v1/attach/requests/:id/approve  批准接入请求（过操作密码门 → 建立接入 / 装 grant）
//   - POST   /v1/attach/requests/:id/reject   拒绝接入请求

// validAttachMode / validAttachKind 校验入参（未知值一律拒，fail-closed）。
func validAttachMode(m string) bool { return m == wire.AttachModeTool || m == wire.AttachModeObserve }
func validAttachKind(k string) bool { return k == wire.AttachKindShell || k == wire.AttachKindAgent }

// reclaimAttach 收回一次接入的公共副作用（撤 grant +（可选）杀镜像 + 推 attach.closed + 刷机群快照）。
// registry 记录的移除由调用方前置（close / pruneExpired / takeBySession 各自语义不同）。killMirror=false
// 用于「镜像会话已自亡」的反向联动（[E3]，人死不再补刀）。
// 返回 grant 处置审计注记（联动真撤 / 被其它接入保住 / 常设保留三态可辨），
// 调用方拼进 AuditAttachClose 等条目的 Detail；无 grant / 无行可收 → 空串不注。
func (a *App) reclaimAttach(att AttachSession, killMirror bool, reason string) string {
	note := ""
	if att.Grant && att.OriginMachine != "" {
		// 只解除本 attach 对「接管联动」形态委派的持有——用户直设常设 / 审批「始终允许」
		// 的持久委派绝不随会话/接入终结被收；同路由其它在途 attach 的持有不受影响，最后一个持有者离场才真撤。
		outcome := a.crossAuthz.RevokeAttachDelegation(att.Owner, att.OriginMachine, att.TargetMachine, att.ID)
		note = attachGrantNote(outcome)
	}
	if killMirror && att.MirrorSessionID != "" {
		a.killDaemonSession(att.TargetMachine, att.MirrorSessionID)
	}
	a.pushAttachClosed(att, reason)
	// 「被控中」标记随接入收回即时消失（[E3]，fleet 快照 attachControlled 派生自 attach registry）。
	a.broadcastFleet()
	return note
}

// attachGrantNote 把 grant 处置结论映射为审计 Detail 尾注（web AuthzView translateDetail 认这些 token）。
func attachGrantNote(outcome AttachDelegationReclaim) string {
	switch outcome {
	case AttachReclaimRevoked:
		return " · grant=reclaimed"
	case AttachReclaimHeld:
		return " · grant=held"
	case AttachReclaimKeptPersistent:
		return " · grant=persistent"
	default: // AttachReclaimNone：无行可收（已到期/已显式撤销），不注
		return ""
	}
}

// closeAttachesForSession —— 会话真终结时的接入反向联动。挂在所有 sessions.Done
// 落点（session.done / 离线收尸 / 挂起超时 / daemon 重启对账）之后：
//   - 该会话是某接入的**发起会话** → 全套收回（撤 grant + 杀镜像 + 推 closed）——治「关了大屏（发起会话），
//     授权和小屏（镜像会话）还挂着」；
//   - 该会话是某接入的**镜像会话**（自亡）→ 收回记录 + 撤 grant + 推 closed（拆 PiP），不再回杀。
func (a *App) closeAttachesForSession(sessionID string) {
	for _, att := range a.attaches.takeBySession(sessionID) {
		originDied := att.OriginSessionID == sessionID
		reason := "mirror_closed"
		if originDied {
			reason = "origin_closed"
		}
		note := a.reclaimAttach(att, originDied, reason)
		a.audit.Log(AuditEntry{
			Kind: AuditAttachClose, Actor: att.Owner, MachineID: att.TargetMachine,
			Target: att.Root, Result: "ok", Detail: "attach=" + att.ID + " " + reason + " (session=" + sessionID + ")" + note,
		})
	}
}

// pushAttachClosed 定向推 attach.closed 给发起 owner 的在线 web（拆 PiP）。
func (a *App) pushAttachClosed(att AttachSession, reason string) {
	if a.hub == nil || att.Owner == "" || isDevEscapeActor(att.Owner) {
		return
	}
	f, err := wire.NewFrame(wire.TypeAttachClosed, wire.AttachClosed{
		AttachID: att.ID, MirrorSessionID: att.MirrorSessionID, Reason: reason,
	})
	if err != nil {
		return
	}
	a.hub.BroadcastFiltered(f, func(actor string) bool { return actor == att.Owner })
}

// ── [R6] agent 主动请求接入 ──

// handleAttachRequest 处理 agent 主动请求接入（daemon→relay）：owner 强校验后**生成待审批请求**
// （不自动放行）+ 推 owner web + 审计。批准在 postAttachRequestApprove（过操作密码门）。
func (a *App) handleAttachRequest(originMachine string, f wire.Frame) {
	var req wire.AttachRequest
	if f.Decode(&req) != nil || req.ReqID == "" {
		return
	}
	reply := func(status, requestID, errMsg string) {
		a.sendRemoteToOrigin(originMachine, wire.TypeAttachRequestResult, wire.AttachRequestResult{
			ReqID: req.ReqID, Status: status, RequestID: requestID, Error: errMsg,
		})
	}
	if !validAttachMode(req.Mode) || !validAttachKind(req.Kind) {
		reply(wire.AttachStatusError, "", "invalid mode|kind")
		return
	}
	// owner 强校验（以连接登记身份为准）：agent 只能请求接入**同 owner（自有）**机；跨 owner → 拒 + 审计越权。
	owner, match, ownerErr := a.sameOwner(originMachine, req.TargetMachineID)
	if ownerErr != nil {
		reply(wire.AttachStatusError, "", "machine ownership temporarily unavailable")
		return
	}
	if !match {
		a.denyCrossTenant(a.remoteActor(originMachine), req.TargetMachineID, "", "attach.request")
		reply(wire.AttachStatusDenied, "", "cross-machine owner mismatch")
		return
	}
	// 禁自环：agent 不能请求接入自己所在机（source==target，[真机验反馈]）。sameOwner 对同机恒 true，不拦。
	if originMachine == req.TargetMachineID {
		reply(wire.AttachStatusDenied, "", "same machine attach forbidden")
		return
	}
	// 到期锁接管：建 pending 前早拒——agent 即时收到诚实因由，不占待审批队列
	// （批准侧 postAttachRequestApprove 另有权威闸兜底，此处是体验层早拒）。
	if d := a.gateProvider().Check(context.Background(), ext.GateRemoteControl, owner, "", ""); d != nil {
		a.auditRemote(AuditAttachRequest, originMachine, req.OriginActor, req.TargetMachineID, "attach_request",
			req.Reason, wire.RemoteStatusDenied, d.AuditDetail)
		reply(wire.AttachStatusDenied, "", d.Message)
		return
	}
	if !a.hub.DaemonOnline(req.TargetMachineID) {
		reply(wire.AttachStatusError, "", "target machine offline")
		return
	}
	// 权威机器级授权已在 relay：命中 fleet unlock / 点对点委派时直接告诉 agent 执行 remote_*，
	// 不写 attach pending、不推红点/弹卡，也不用 Decide 探测（未命中会制造单事件 pending）。
	if a.crossAuthz.PreauthorizedRoute(owner, originMachine, req.TargetMachineID) {
		reply(wire.AttachStatusAlreadyAuthorized, "", "")
		return
	}
	pending, created := a.attaches.addRequest(AttachRequestPending{
		Owner: owner, OriginMachine: originMachine, TargetMachine: req.TargetMachineID,
		Mode: req.Mode, Kind: req.Kind, Root: req.Root, Agent: req.Agent, Reason: req.Reason,
	})
	if created {
		a.pushAttachPending(owner, pending)
		a.onAccessPendingCreated(owner, accessAttachRef(pending.ID))
		a.auditRemote(AuditAttachRequest, originMachine, req.OriginActor, req.TargetMachineID, "attach_request",
			attachReqSummary(pending), "pending", "agent requested attach")
	}
	reply(wire.AttachStatusPending, pending.ID, "")
}

// pushAttachPending 定向推 attach.pending-new 给发起 owner 的在线 web（授权中心红点乐观 +1）。
func (a *App) pushAttachPending(owner string, req AttachRequestPending) {
	if a.hub == nil || owner == "" || isDevEscapeActor(owner) {
		return
	}
	f, err := wire.NewFrame(wire.TypeAttachPendingNew, attachReqToWire(req))
	if err != nil {
		return
	}
	// 帧里带着目录、智能体与理由：只给本人网页连接（精确 owner + userWeb），委托票、daemon 不收（汇流 SR2-2）。
	a.hub.BroadcastFilteredConn(f, func(c *wsConn) bool { return c.userWeb && c.actor == owner })
}

// pushAttachRequestResolved 定向推 attach.request.resolved 给 owner 的在线 web：
// 过期 / 他端批 / 他端拒时各端弹卡 + 授权中心列表即时出队，不留幽灵卡。红点收敛真态仍以 REST 为准
// （三段式红线不变）。
func (a *App) pushAttachRequestResolved(owner, id, reason string) {
	if a.hub == nil || owner == "" || isDevEscapeActor(owner) {
		return
	}
	f, err := wire.NewFrame(wire.TypeAttachRequestResolved, wire.AttachRequestResolved{ID: id, Reason: reason})
	if err != nil {
		return
	}
	a.hub.BroadcastFilteredConn(f, func(c *wsConn) bool { return c.userWeb && c.actor == owner })
}

// attachRequestSweepInterval —— 待审批接入请求过期主动收口周期（惰性 prune 之外的后台兜底，
// 分钟级粒度足够；到期即移除 + 推 resolved{expired} 让各端弹卡出队，治「过期请求继续占红点」）。
const attachRequestSweepInterval = 30 * time.Second

// sweepExpiredAttachRequests 跑一轮过期收口：移除过期请求 + 定向推 resolved{expired}（按 owner）+ 审计。
func (a *App) sweepExpiredAttachRequestsContext(ctx context.Context) {
	// 跨机单条待授权的过期也在这一轮里冲出去（[汇流 DC-5b]）：各自产出 expired 终态，经终态投递推帧、结清通知。
	if a.crossAuthz != nil {
		if s, ok := a.crossAuthz.(interface{ SweepExpiredContext(context.Context) }); ok {
			s.SweepExpiredContext(ctx)
		} else {
			a.crossAuthz.SweepExpired()
		}
	}
	for _, req := range a.attaches.takeExpiredRequestsContext(ctx) {
		a.pushAttachRequestResolved(req.Owner, req.ID, "expired")
		e := AuditEntry{
			Kind: AuditAttachRequest, Actor: req.Owner, MachineID: req.TargetMachine,
			Target: req.Root, Result: "expired", Detail: attachReqSummary(req) + " (agent-requested, TTL)",
		}
		e.Ctx = ctx
		a.audit.Log(e)
	}
}

// onceApproveTTL —— 「允许一次」批准装的短到期 backstop：足够 agent 收到 pending 后
// 重连完成本次接入，随后自动收回，避免临时 attach-linked 放行意外长留。生命周期主路仍是 attach-linked
// reclaim（会话/接入终结收回），此为兜底。非真·单次（见 2d 取舍）。
const onceApproveTTL = ext.OnceApproveTTL

// ── 小工具 ──

func attachReqToWire(r AttachRequestPending) wire.AttachPendingReq {
	w := wire.AttachPendingReq{
		ID: r.ID, OriginMachine: r.OriginMachine, TargetMachine: r.TargetMachine,
		Mode: r.Mode, Kind: r.Kind, Root: r.Root, Agent: r.Agent, Reason: r.Reason, CreatedAt: r.CreatedAt,
	}
	if exp, ok := r.ExpiresAtTime(); ok {
		w.ExpiresAt = &exp // TTL>0 → 透出到期时刻供 web 倒计时；<=0 省略=永不过期
	}
	return w
}

func attachReqSummary(r AttachRequestPending) string {
	d := "mode=" + r.Mode + " kind=" + r.Kind
	if r.Root != "" {
		d += " root=" + r.Root
	}
	return d
}
