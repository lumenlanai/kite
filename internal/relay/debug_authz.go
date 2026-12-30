package relay

import (
	"context"
	"fmt"

	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/wire"
)

// debug_authz.go —— 调试页工具的跨电脑授权判定。
//
// 本网页 / 已授权应用桥接直接放行；会话里的智能体管自己所在电脑直接放行，
// 管别的电脑走跨电脑四粒度授权；没有会话身份的（远程凭据、外部委托应用）
// 对任何电脑都走跨电脑授权。五个会读到页面内容或开页面的工具共用一个判断。

// debugCaller 是一次调试页调用背后的身份：本人网页 / 应用桥接、会话里的智能体，
// 或没有会话身份的凭据（External 指向那枚凭据）。
type debugCaller struct {
	User     bool
	Origin   string
	Name     string
	External *agentCredential
	by       string
}

func (c debugCaller) debugBy() string {
	if c.by != "" {
		return c.by
	}
	if c.User {
		return "user"
	}
	return "agent"
}

func (c debugCaller) onOwnMachine(machineID string) bool {
	return c.External == nil && c.Origin != "" && c.Origin == machineID
}

// debugCallerOf 从本次工具调用的上下文里认出发起方。
func (a *App) debugCallerOf(ctx context.Context, owner string) debugCaller {
	_ = owner
	c, ok := ctx.Value(sessionToolAgentKey{}).(agentCredential)
	if !ok {
		return debugCaller{User: true, by: "user"}
	}
	if c.App != nil {
		// 本人在云鸢里打开的已安装应用：等同本人，审计里记 app。
		return debugCaller{User: true, Origin: "app:" + c.App.InstallID, Name: c.App.Title, by: "app"}
	}
	if sid := callerSessionOf(c); sid != "" {
		if s, exists := a.sessions.Get(sid); exists && s.MachineID != "" {
			return debugCaller{Origin: s.MachineID, Name: c.Name, by: "agent"}
		}
	}
	ext := c
	origin := c.ID
	if origin == "" {
		origin = c.Name
	}
	return debugCaller{Origin: origin, Name: c.Name, External: &ext, by: "agent"}
}

func debugAuthzCommand(port int) string {
	if port > 0 {
		return fmt.Sprintf("port %d", port)
	}
	return "list ports"
}

func debugAuditTarget(port int) string {
	if port > 0 {
		return fmt.Sprintf("port=%d", port)
	}
	return "list ports"
}

// announceAccessPending 在跨电脑待授权事件首次创建时推红点、出「等你决定」卡、发通知。
// 跨机写类调用与调试页工具共用这三步；复用已有事件（Fresh=false）不再提醒。
func (a *App) announceAccessPending(owner string, pending *PendingEvent) {
	if pending == nil {
		return
	}
	a.pushAuthzPending(owner, pending)
	a.onAccessPendingCreated(owner, accessCommandRef(pending.ID))
	if a.notifyChannels != nil {
		a.notifyChannels.DispatchAuthzPending(owner, pending)
	}
}

// debugTargetAllowed 是五个「判」共用的跨电脑判断。
// 放行返回 nil；没放行时确保有一张单事件待授权申请（首次创建才提醒），并记既有
// debug.tunnel.denied 审计（含来源电脑与等待同意），立即返回 op_password_required。
func (a *App) debugTargetAllowed(ctx context.Context, owner string, who debugCaller, machineID string, port int) error {
	_ = ctx
	if who.User {
		return nil
	}
	if who.onOwnMachine(machineID) {
		return nil
	}
	origin := who.Origin
	if origin == "" && who.External != nil {
		origin = who.External.ID
	}
	command := debugAuthzCommand(port)
	req := CrossMachineReq{
		Owner: owner, OriginMachine: origin, TargetMachine: machineID,
		Action: wire.RemoteActionDebugPage, Command: command,
	}
	decided := a.crossAuthz.DecidePark(req, PendingSnapshot{Source: pendingSourceMCP, Asker: who.Name})
	if decided.Decision == CrossAllow {
		return nil
	}
	if decided.Fresh {
		a.announceAccessPending(owner, decided.Pending)
	}
	a.audit.Log(AuditEntry{
		Kind: AuditDebugTunnelDenied, MachineID: machineID, Actor: owner,
		Target: debugAuditTarget(port), Result: "denied",
		Detail: fmt.Sprintf("source=%s waiting approval by=%s", origin, who.debugBy()),
	})
	return hintedError{code: "op_password_required", hint: agenttext.T(a.accountAgentLocale(owner), "debug.tool.approval_pending", nil)}
}
