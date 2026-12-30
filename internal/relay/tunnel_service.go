package relay

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/wire"
)

// tunnelFailure 是共用服务函数回给网页接口与智能体工具的一份失败：
// Code 是稳定错误码（原样给网页/应用/工具），Status 是网页接口沿用的 HTTP 状态。
type tunnelFailure struct {
	Code   string
	Status int
}

func (f *tunnelFailure) Error() string {
	if f == nil {
		return ""
	}
	return f.Code
}

func tunnelFail(status int, code string) *tunnelFailure {
	return &tunnelFailure{Code: code, Status: status}
}

// openTunnelFor 开一条调试隧道，或复用同一端口已经开着的那一条（并把有效期顺延）。
// 网页接口与智能体工具共用这一份：owner 校验与机器范围由调用方先判，这里只走
// 承载域/额度/端口策略/机器在线/分配与审计这条统一的路。by 是 user / agent / app。
func (a *App) openTunnelFor(ctx context.Context, actor string, in tunnelOpenRequest, machineID, by string) (tunnelView, *tunnelFailure) {
	view, fail, _ := a.openTunnelForReuse(ctx, actor, in, machineID, by, "")
	return view, fail
}

// openTunnelForReuse 是 openTunnelFor 的实现：requiredID 非空时只允许刷新 / 复用到这条
// 已匹配的存活隧道；它若已关闭或到期，回 lost=true 且绝不新建隧道，由调用方补走跨电脑授权后再开。
func (a *App) openTunnelForReuse(ctx context.Context, actor string, in tunnelOpenRequest, machineID, by, requiredID string) (tunnelView, *tunnelFailure, bool) {
	if !a.tunnelEdge.enabled() {
		return tunnelView{}, tunnelFail(http.StatusServiceUnavailable, "tunnel.unconfigured"), false
	}
	if allowed, code, _ := a.evaluateGate(ext.GateTunnelOpen, actor, ""); !allowed {
		a.audit.Log(AuditEntry{
			Kind: AuditDebugTunnelDenied, MachineID: machineID, Actor: actor,
			Result: "denied", Detail: appAuditDetail(ctx, "open:"+code+" by="+by),
		})
		return tunnelView{}, tunnelFail(http.StatusPaymentRequired, tunnelGateCode(code)), false
	}
	meta := tunnelMeta{Label: strings.TrimSpace(in.Label), Title: wire.CleanDebugText(in.Title, wire.DebugTunnelRequestMaxTitle)}
	path, pathOK := wire.SafeDebugPath(in.Path)
	if !pathOK {
		return tunnelView{}, tunnelFail(http.StatusBadRequest, "tunnel.path_invalid"), false
	}
	meta.Path = path
	if code, ok := portAllowedForTunnel(in.Port, a.cfg.TunnelBlockedPorts); !ok {
		a.audit.Log(AuditEntry{
			Kind: AuditDebugTunnelDenied, MachineID: machineID, Actor: actor,
			Target: fmt.Sprintf("port=%d", in.Port), Result: "denied", Detail: appAuditDetail(ctx, code+" by="+by),
		})
		return tunnelView{}, tunnelFail(http.StatusForbidden, "tunnel."+code), false
	}
	if !a.hub.DaemonOnline(machineID) {
		return tunnelView{}, tunnelFail(http.StatusConflict, "machine.offline"), false
	}
	if !a.hub.DaemonSupportsDebugTunnel(machineID) {
		// 旧版本诚实告知，不发一个会被静默忽略的帧假装开了。
		return tunnelView{}, tunnelFail(http.StatusConflict, "machine.upgrade_required"), false
	}

	if requiredID != "" {
		rec, ok := a.tunnelStore.Get(requiredID)
		if !ok || rec.Owner != actor || rec.MachineID != machineID || int(rec.Port) != in.Port {
			return tunnelView{}, nil, true
		}
		fresh, ok := a.tunnelStore.Refresh(requiredID, tunnelRefresh{
			Title: meta.Title, Agent: meta.Agent, Path: meta.Path, SetPath: true, Renew: a.cfg.TunnelTTL,
		})
		ticket, ticketOK := a.tunnelStore.IssueTicket(requiredID)
		if !ok || !ticketOK {
			return tunnelView{}, nil, true
		}
		a.announceAppEvent(actor, "debug", fresh.ID)
		a.audit.Log(AuditEntry{
			Kind: AuditDebugTunnelOpen, MachineID: machineID, Actor: actor,
			Target: fmt.Sprintf("port=%d", in.Port), Result: "ok",
			Detail: appAuditDetail(ctx, fmt.Sprintf("tunnel=%s reuse until=%s by=%s", fresh.ID, fresh.ExpiresAt.UTC().Format(time.RFC3339), by)),
		})
		v := a.tunnelViewOf(fresh, ticket)
		v.reused = true
		return v, nil, false
	}

	// 这个端口已经开着一条：复用它——名称 / 页面换成这一次的、有效期顺延，
	// 领一张新票进去。不再同一个端口开出第二条、各自计时。
	if existing, found := a.tunnelStore.FindLive(actor, machineID, uint16(in.Port)); found {
		fresh, ok := a.tunnelStore.Refresh(existing.ID, tunnelRefresh{
			Title: meta.Title, Agent: meta.Agent, Path: meta.Path, SetPath: true, Renew: a.cfg.TunnelTTL,
		})
		ticket, ticketOK := a.tunnelStore.IssueTicket(existing.ID)
		if ok && ticketOK {
			a.announceAppEvent(actor, "debug", fresh.ID)
			a.audit.Log(AuditEntry{
				Kind: AuditDebugTunnelOpen, MachineID: machineID, Actor: actor,
				Target: fmt.Sprintf("port=%d", in.Port), Result: "ok",
				Detail: appAuditDetail(ctx, fmt.Sprintf("tunnel=%s reuse until=%s by=%s", fresh.ID, fresh.ExpiresAt.UTC().Format(time.RFC3339), by)),
			})
			v := a.tunnelViewOf(fresh, ticket)
			v.reused = true
			return v, nil, false
		}
		// 恰好在这一刻到期了：照常开一条新的。
	}

	rec, ticket, err := a.tunnelStore.Create(actor, machineID, uint16(in.Port), meta, a.cfg.TunnelTTL)
	if err != nil {
		a.log.Warn("relay: 开调试隧道失败", zap.Error(err))
		status, code := tunnelOpenFailure(err)
		return tunnelView{}, tunnelFail(status, code), false
	}
	a.announceAppEvent(actor, "debug", rec.ID)
	a.tunnelStreams.Register(rec.ID, machineID, rec.Port)
	a.audit.Log(AuditEntry{
		Kind: AuditDebugTunnelOpen, MachineID: machineID, Actor: actor,
		Target: fmt.Sprintf("port=%d", in.Port), Result: "ok",
		Detail: appAuditDetail(ctx, fmt.Sprintf("tunnel=%s ttl=%s by=%s", rec.ID, a.cfg.TunnelTTL, by)),
	})
	return a.tunnelViewOf(rec, ticket), nil, false
}

// renewTunnelFor 给一条仍然有效的隧道续期。验证要做很久时用户或智能体点一下就够了；
// 与开隧道同一道额度闸：续期就是让这条地址继续搬字节。by 是 user / agent / app。
func (a *App) renewTunnelFor(ctx context.Context, actor, id, by string) (tunnelView, *tunnelFailure) {
	rec, ok := a.tunnelStore.Get(id)
	if !ok || rec.Owner != actor {
		return tunnelView{}, tunnelFail(http.StatusNotFound, "tunnel.not_found")
	}
	if allowed, code, _ := a.evaluateGate(ext.GateTunnelOpen, actor, ""); !allowed {
		a.audit.Log(AuditEntry{
			Kind: AuditDebugTunnelDenied, MachineID: rec.MachineID, Actor: actor,
			Result: "denied", Detail: appAuditDetail(ctx, "renew:"+code+" by="+by),
		})
		return tunnelView{}, tunnelFail(http.StatusPaymentRequired, tunnelGateCode(code))
	}
	fresh, ok := a.tunnelStore.Refresh(id, tunnelRefresh{Renew: a.cfg.TunnelTTL})
	if !ok {
		return tunnelView{}, tunnelFail(http.StatusNotFound, "tunnel.not_found")
	}
	a.announceAppEvent(actor, "debug", fresh.ID)
	a.audit.Log(AuditEntry{
		Kind: AuditDebugTunnelOpen, MachineID: fresh.MachineID, Actor: actor,
		Target: fmt.Sprintf("port=%d", fresh.Port), Result: "ok",
		Detail: appAuditDetail(ctx, fmt.Sprintf("tunnel=%s renew by=%s until=%s", fresh.ID, by, fresh.ExpiresAt.UTC().Format(time.RFC3339))),
	})
	return a.tunnelViewOf(fresh, ""), nil
}

// closeTunnelFor 关一条隧道并记既有审计 debug.tunnel.close。by 是 user / agent / app。
func (a *App) closeTunnelFor(ctx context.Context, actor, id, by string) *tunnelFailure {
	rec, ok := a.tunnelStore.Get(id)
	if !ok || rec.Owner != actor {
		return tunnelFail(http.StatusNotFound, "tunnel.not_found")
	}
	a.closeDebugTunnel(id, by)
	a.audit.Log(AuditEntry{
		Kind: AuditDebugTunnelClose, MachineID: rec.MachineID, Actor: actor,
		Target: fmt.Sprintf("port=%d", rec.Port), Result: "ok",
		Detail: appAuditDetail(ctx, fmt.Sprintf("tunnel=%s reason=%s by=%s lived=%s", id, by, by, time.Since(rec.CreatedAt).Round(time.Second))),
	})
	return nil
}

// listeningPortsFor 列一台机器上正在监听的本机端口（网页接口与智能体工具共用）。
// 失败时返回稳定码与网页沿用的状态；探不了时 status=unavailable、ports 为空列表，不冒充「没有端口」。
func (a *App) listeningPortsFor(ctx context.Context, actor, machineID string) (string, []listeningPortsView, *tunnelFailure) {
	_ = ctx
	if !a.hub.DaemonOnline(machineID) {
		return "", nil, tunnelFail(http.StatusConflict, "machine.offline")
	}
	if !a.hub.DaemonSupportsDebugPorts(machineID) {
		return "", nil, tunnelFail(http.StatusConflict, "machine.upgrade_required")
	}

	reqID := uuid.NewString()
	ch := a.debugPorts.awaitMachine(reqID, machineID)
	defer a.debugPorts.cancel(reqID)

	f, err := wire.NewFrame(wire.TypeDebugPortsRequest, wire.DebugPortsRequest{ReqID: reqID})
	if err != nil {
		return "", nil, tunnelFail(http.StatusInternalServerError, "ports.request_failed")
	}
	f.MachineID = machineID
	if !a.hub.SendToDaemon(machineID, f) {
		return "", nil, tunnelFail(http.StatusConflict, "machine.offline")
	}

	select {
	case resp := <-ch:
		if resp.Status != wire.DebugPortsStatusOK {
			// 探不了就说探不了，不回一个空列表冒充「没有端口在跑」。
			return "unavailable", []listeningPortsView{}, nil
		}
		out := make([]listeningPortsView, 0, len(resp.Ports))
		for _, p := range resp.Ports {
			reason, ok := portAllowedForTunnel(p.Port, a.cfg.TunnelBlockedPorts)
			out = append(out, listeningPortsView{
				Port: p.Port, PID: p.PID, Command: p.Command,
				Openable: ok, Reason: reason,
			})
		}
		return "ok", out, nil
	case <-time.After(debugPortsWait):
		return "", nil, tunnelFail(http.StatusGatewayTimeout, "ports.timeout")
	}
}
