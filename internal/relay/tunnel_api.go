package relay

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/wire"
)

// ── 调试隧道的控制面──
//
// 开、列、关三件事都在这里，每一件都过同一道门：owner 守门 → 机器在线与能力预判 →
// 端口策略 → 审计。API 只回码与事实，文案由前端出。

// tunnelOpenRequest 是「把这台机器的这个端口开出来看」的请求体。
type tunnelOpenRequest struct {
	Port  int    `json:"port"`
	Label string `json:"label"`
	// Path 是打开后直接落到的站内路径，可空。
	Path string `json:"path"`
	// Title 是列表里的名字，可空。
	Title string `json:"title"`
	// AskID 是「从一条申请点开」时那条通知的编号：端口 / 路径 / 名称 / agent
	// 一律以申请里登记的为准（前端传的只当占位），开成之后那条申请标为已处理。
	AskID string `json:"askId"`
}

// tunnelView 是回给前端的一条隧道。
type tunnelView struct {
	ReviewFocus  *wire.ReviewFocus `json:"reviewFocus,omitempty"`
	ID           string            `json:"id"`
	MachineID    string            `json:"machineId"`
	MachineLabel string            `json:"machineLabel,omitempty"` // 机器显示名（界面上不出现机器 id）
	Port         int               `json:"port"`
	Label        string            `json:"label,omitempty"`
	Title        string            `json:"title,omitempty"`
	Path         string            `json:"path,omitempty"`
	Agent        string            `json:"agent,omitempty"`
	URL          string            `json:"url"`
	OpenURL      string            `json:"openUrl"`            // url + path：复制给别人 / 已有 cookie 时直接进
	EnterURL     string            `json:"enterUrl,omitempty"` // 只在刚开出来 / 刚领票时给：带一次性票的进入地址
	CreatedAt    time.Time         `json:"createdAt"`
	ExpiresAt    time.Time         `json:"expiresAt"`
}

// tunnelBaseURL 拼一条隧道的公网地址。
func (a *App) tunnelBaseURL(rec *tunnelRecord) string {
	if rec.ExternalPort != 0 {
		return a.tunnelEdge.externalScheme() + "://" + net.JoinHostPort(a.cfg.TunnelHost, strconv.Itoa(rec.ExternalPort))
	}
	return "https://" + tunnelSubdomainPrefix + rec.ID + "." + a.cfg.TunnelDomain
}

func tunnelOpenFailure(err error) (int, string) {
	switch {
	case errors.Is(err, errTunnelMemberLimit):
		return http.StatusTooManyRequests, errTunnelMemberLimit.Error()
	case errors.Is(err, errTunnelPortsExhausted):
		return http.StatusServiceUnavailable, errTunnelPortsExhausted.Error()
	default:
		return http.StatusInternalServerError, "tunnel.create_failed"
	}
}

func tunnelGateCode(code string) string {
	if strings.HasPrefix(code, "team_license_") {
		return code
	}
	return "tunnel." + code
}

// tunnelEnterURL 拼一条带一次性票的进入地址；path 非空时带上 next，兑票之后直接落到那一页。
func (a *App) tunnelEnterURL(rec *tunnelRecord, ticket string) string {
	return a.tunnelEnterURLAt(rec, ticket, rec.Path)
}

func (a *App) tunnelViewOf(rec *tunnelRecord, ticket string) tunnelView {
	v := tunnelView{
		ID: rec.ID, MachineID: rec.MachineID, MachineLabel: a.machineLabelFor(rec.MachineID),
		Port: int(rec.Port), Label: rec.Label, Title: rec.Title, Path: rec.Path, Agent: rec.Agent, ReviewFocus: rec.Focus,
		URL: a.tunnelBaseURL(rec), CreatedAt: rec.CreatedAt, ExpiresAt: rec.ExpiresAt,
	}
	v.OpenURL = v.URL + rec.Path
	if ticket != "" {
		v.EnterURL = a.tunnelEnterURL(rec, ticket)
	}
	return v
}

// machineLabelFor 取一台机器给人看的名字：用户改的显示名 → 主机名 → 机器 id。
// 界面上不该出现机器 id（红线：界面上只出现用户能懂的话），id 只是最后的兜底。
func (a *App) machineLabelFor(machineID string) string {
	if a.registry != nil {
		if m, ok := a.registry.Get(machineID); ok {
			if strings.TrimSpace(m.DisplayName) != "" {
				return m.DisplayName
			}
			if strings.TrimSpace(m.Hostname) != "" {
				return m.Hostname
			}
		}
	}
	return machineID
}

// portAllowedForTunnel 判一个端口能不能开成隧道。
//
// 这是**服务端的硬约束**，与「用户点了哪个端口」是两回事：
// 特权端口（<1024）上跑的通常是系统服务（SSH、邮件、数据库代理…），把它们暴露到公网
// 不是调试，是开后门。用户想开的调试页从来不在这个区间。
func portAllowedForTunnel(port int, blocked map[int]bool) (string, bool) {
	if port <= 0 || port > 65535 {
		return "port_invalid", false
	}
	if port < 1024 {
		return "port_privileged", false
	}
	if blocked[port] {
		return "port_blocked", false
	}
	return "", true
}

// postDebugTunnelFromAsk 处理带 askId 的开隧道（旧网页的「打开」， 随垫片删除；新网页走 POST /v1/decisions/:id/open）。
//
//	vw_ 待看记录 → 统一的打开服务（权限、占位、冻结快照、落定）；
//	旧的调试页通知（ntf_ 等，不管 pending 还是已处理）→ 410 ask.superseded，不发票、不结算；
//	其它引用 → 404 ask.not_found。
func (a *App) postDebugTunnelFromAsk(c *gin.Context, actor, machineID, askID string) {
	ctx := c.Request.Context()
	if !isViewRef(askID) {
		legacy, err := a.legacyDebugAskRef(ctx, actor, askID)
		switch {
		case err != nil:
			c.JSON(http.StatusServiceUnavailable, gin.H{"code": "ask.store_unavailable"})
		case legacy:
			c.JSON(http.StatusGone, gin.H{"code": "ask.superseded"})
		default:
			c.JSON(http.StatusNotFound, gin.H{"code": "ask.not_found"})
		}
		return
	}
	// 前端传的机器必须就是这条记录登记的那台：对不上一律当不存在（不泄露它在别的机器上）。
	if v, ok, err := a.views.Get(ctx, actor, askID); err == nil && ok && v.MachineID != machineID {
		c.JSON(http.StatusBadRequest, gin.H{"code": "tunnel.bad_request"})
		return
	}
	res, oerr := a.openView(ctx, viewOpenIn{Actor: actor, ViewID: askID, Via: webOpenVia(c)})
	if oerr != nil {
		code := oerr.Code
		status := oerr.Status
		switch code {
		case viewCodeNotFound, viewCodeGone:
			// 旧网页只认 ask.not_found（显示「这条请求已经不在了」）。
			code, status = "ask.not_found", http.StatusNotFound
		case viewCodeStoreDown:
			code = "ask.store_unavailable"
		case viewCodeBusy:
			code = "ask.busy"
		}
		c.JSON(status, gin.H{"code": code})
		return
	}
	status := http.StatusCreated
	if res.Reused {
		status = http.StatusOK
	}
	tv := a.tunnelViewOf(res.Rec, res.Ticket)
	tv.EnterURL = a.tunnelEnterURLAt(res.Rec, res.Ticket, res.View.Path)
	c.JSON(status, tv)
}

// postDebugTunnel 开一条调试隧道（POST /v1/machines/:id/debug-tunnels）。
func (a *App) postDebugTunnel(c *gin.Context) {
	machineID := c.Param("id")
	actor := webActor(c)
	if !a.guardMachineOwner(c, machineID, actor) {
		return // guard 内部已写 403
	}
	var req tunnelOpenRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"code": "tunnel.bad_request"})
		return
	}
	// 从申请点开：askId 的分派放在最前面（第二步数据合并起）。vw_ 走打开服务；
	// 旧的调试页通知（ntf_ 等）一律 410 ask.superseded：不发票、不结算。
	if askID := strings.TrimSpace(req.AskID); askID != "" {
		a.postDebugTunnelFromAsk(c, actor, machineID, askID)
		return
	}
	if !a.tunnelEdge.enabled() {
		c.JSON(http.StatusServiceUnavailable, gin.H{"code": "tunnel.unconfigured"})
		return
	}
	// 流量额度闸：隧道搬的字节计费，所以额度用尽时不再开新的。
	// 已经开着的一律不断——用户正看着的东西不该在他眼前消失（同「已在跑会话不杀」那条红线）。
	// 这道闸与起会话共用 evaluateTrafficQuota，判定与话术不分两套。
	if allowed, code, _ := a.evaluateGate(ext.GateTunnelOpen, actor, ""); !allowed {
		a.audit.Log(AuditEntry{
			Kind: AuditDebugTunnelDenied, MachineID: machineID, Actor: actor,
			Result: "denied", Detail: "open:" + code,
		})
		c.JSON(http.StatusPaymentRequired, gin.H{"code": tunnelGateCode(code)})
		return
	}
	meta := tunnelMeta{Label: strings.TrimSpace(req.Label), Title: wire.CleanDebugText(req.Title, wire.DebugTunnelRequestMaxTitle)}
	path, pathOK := wire.SafeDebugPath(req.Path)
	if !pathOK {
		c.JSON(http.StatusBadRequest, gin.H{"code": "tunnel.path_invalid"})
		return
	}
	meta.Path = path
	if code, ok := portAllowedForTunnel(req.Port, a.cfg.TunnelBlockedPorts); !ok {
		a.audit.Log(AuditEntry{
			Kind: AuditDebugTunnelDenied, MachineID: machineID, Actor: actor,
			Target: fmt.Sprintf("port=%d", req.Port), Result: "denied", Detail: code,
		})
		c.JSON(http.StatusForbidden, gin.H{"code": "tunnel." + code})
		return
	}
	if !a.hub.DaemonOnline(machineID) {
		c.JSON(http.StatusConflict, gin.H{"code": "machine.offline"})
		return
	}
	if !a.hub.DaemonSupportsDebugTunnel(machineID) {
		// 旧版本诚实告知，不发一个会被静默忽略的帧假装开了。
		c.JSON(http.StatusConflict, gin.H{"code": "machine.upgrade_required"})
		return
	}

	// 这个端口已经开着一条：复用它——名称 / 页面换成这一次的、有效期顺延，
	// 领一张新票进去。不再同一个端口开出第二条、各自计时。
	if existing, found := a.tunnelStore.FindLive(actor, machineID, uint16(req.Port)); found {
		fresh, ok := a.tunnelStore.Refresh(existing.ID, tunnelRefresh{
			Title: meta.Title, Agent: meta.Agent, Path: meta.Path, SetPath: true, Renew: a.cfg.TunnelTTL,
		})
		ticket, ticketOK := a.tunnelStore.IssueTicket(existing.ID)
		if ok && ticketOK {
			a.announceAppEvent(actor, "debug", fresh.ID)
			a.audit.Log(AuditEntry{
				Kind: AuditDebugTunnelOpen, MachineID: machineID, Actor: actor,
				Target: fmt.Sprintf("port=%d", req.Port), Result: "ok",
				Detail: fmt.Sprintf("tunnel=%s reuse until=%s", fresh.ID, fresh.ExpiresAt.UTC().Format(time.RFC3339)),
			})
			c.JSON(http.StatusOK, a.tunnelViewOf(fresh, ticket))
			return
		}
		// 恰好在这一刻到期了：照常开一条新的。
	}

	rec, ticket, err := a.tunnelStore.Create(actor, machineID, uint16(req.Port), meta, a.cfg.TunnelTTL)
	if err != nil {
		a.log.Warn("relay: 开调试隧道失败", zap.Error(err))
		status, code := tunnelOpenFailure(err)
		c.JSON(status, gin.H{"code": code})
		return
	}
	a.announceAppEvent(actor, "debug", rec.ID)
	a.tunnelStreams.Register(rec.ID, machineID, rec.Port)
	detail := fmt.Sprintf("tunnel=%s ttl=%s", rec.ID, a.cfg.TunnelTTL)
	a.audit.Log(AuditEntry{
		Kind: AuditDebugTunnelOpen, MachineID: machineID, Actor: actor,
		Target: fmt.Sprintf("port=%d", req.Port), Result: "ok", Detail: detail,
	})
	c.JSON(http.StatusCreated, a.tunnelViewOf(rec, ticket))
}

// postDebugTunnelTicket 给一条自己名下仍然有效的隧道再领一张一次性进入票
// （POST /v1/debug-tunnels/:tunnelId/ticket）。
//
// 换台设备、换个浏览器，手上没有那枚 host-only cookie，地址栏里的地址就是「已失效」——
// 所以列表里的「打开」永远从这里领票再进，而不是把裸地址扔给浏览器。
func (a *App) postDebugTunnelTicket(c *gin.Context) {
	v, status, code := a.reissueDebugTunnelTicket(c.Request.Context(), webActor(c), c.Param("tunnelId"), "")
	if code != "" {
		c.JSON(status, gin.H{"code": code})
		return
	}
	c.JSON(status, v)
}

// Both console and authenticated embedded pages use the same ownership, quota and audit gate.
func (a *App) reissueDebugTunnelTicket(ctx context.Context, actor, id, path string) (tunnelView, int, string) {
	rec, ok := a.tunnelStore.Get(id)
	if !ok || rec.Owner != actor {
		return tunnelView{}, http.StatusNotFound, "tunnel.not_found"
	}
	if a.checkDebugPort(ctx, actor, rec.MachineID, int(rec.Port)) == "ended" {
		return tunnelView{}, http.StatusNotFound, "tunnel.not_found"
	}
	if ctx.Err() != nil {
		return tunnelView{}, http.StatusRequestTimeout, "tunnel.request_cancelled"
	}
	if allowed, code, _ := a.evaluateGate(ext.GateTunnelOpen, actor, ""); !allowed {
		a.audit.Log(AuditEntry{Kind: AuditDebugTunnelDenied, MachineID: rec.MachineID, Actor: actor,
			Result: "denied", Detail: "reenter:" + code})
		return tunnelView{}, http.StatusPaymentRequired, tunnelGateCode(code)
	}
	ticket, ok := a.tunnelStore.IssueTicket(id)
	if !ok {
		return tunnelView{}, http.StatusNotFound, "tunnel.not_found"
	}
	a.audit.Log(AuditEntry{Kind: AuditDebugTunnelOpen, MachineID: rec.MachineID, Actor: actor,
		Target: fmt.Sprintf("port=%d", rec.Port), Result: "ok", Detail: fmt.Sprintf("tunnel=%s reenter", rec.ID)})
	v := a.tunnelViewOf(rec, ticket)
	if path != "" {
		v.EnterURL = a.tunnelEnterURLAt(rec, ticket, path)
	}
	return v, http.StatusOK, ""
}

// postDebugTunnelRenew 给一条自己名下仍然有效的隧道续期（POST /v1/debug-tunnels/:tunnelId/renew）。
//
// 验证要做很久时，用户自己点一下就够了——不必再花一轮对话、花一次 token 让 agent 替他续。
// 与开隧道同一道额度闸：续期就是让这条地址继续搬字节。
func (a *App) postDebugTunnelRenew(c *gin.Context) {
	actor := webActor(c)
	id := c.Param("tunnelId")
	rec, ok := a.tunnelStore.Get(id)
	if !ok || rec.Owner != actor {
		c.JSON(http.StatusNotFound, gin.H{"code": "tunnel.not_found"})
		return
	}
	if allowed, code, _ := a.evaluateGate(ext.GateTunnelOpen, actor, ""); !allowed {
		a.audit.Log(AuditEntry{Kind: AuditDebugTunnelDenied, MachineID: rec.MachineID, Actor: actor,
			Result: "denied", Detail: "renew:" + code})
		c.JSON(http.StatusPaymentRequired, gin.H{"code": tunnelGateCode(code)})
		return
	}
	fresh, ok := a.tunnelStore.Refresh(id, tunnelRefresh{Renew: a.cfg.TunnelTTL})
	if !ok {
		c.JSON(http.StatusNotFound, gin.H{"code": "tunnel.not_found"})
		return
	}
	a.announceAppEvent(actor, "debug", fresh.ID)
	a.audit.Log(AuditEntry{
		Kind: AuditDebugTunnelOpen, MachineID: fresh.MachineID, Actor: actor,
		Target: fmt.Sprintf("port=%d", fresh.Port), Result: "ok",
		Detail: fmt.Sprintf("tunnel=%s renew by=user until=%s", fresh.ID, fresh.ExpiresAt.UTC().Format(time.RFC3339)),
	})
	c.JSON(http.StatusOK, a.tunnelViewOf(fresh, ""))
}

// listDebugTunnels 列出自己名下仍然有效的隧道（GET /v1/debug-tunnels）。
func (a *App) listDebugTunnels(c *gin.Context) {
	actor := webActor(c)
	recs := a.tunnelStore.ListByOwner(actor)
	out := make([]tunnelView, 0, len(recs))
	for i := range recs {
		out = append(out, a.tunnelViewOf(&recs[i], ""))
	}
	c.JSON(http.StatusOK, gin.H{"tunnels": out, "enabled": a.tunnelEdge.enabled()})
}

// deleteDebugTunnel 关一条隧道（DELETE /v1/debug-tunnels/:tunnelId）。
func (a *App) deleteDebugTunnel(c *gin.Context) {
	id := c.Param("tunnelId")
	actor := webActor(c)
	rec, ok := a.tunnelStore.Get(id)
	if !ok || rec.Owner != actor {
		// 不区分「不存在」与「不是你的」：别人的隧道存不存在不该由这里泄露。
		c.JSON(http.StatusNotFound, gin.H{"code": "tunnel.not_found"})
		return
	}
	a.closeDebugTunnel(id, "user")
	a.audit.Log(AuditEntry{
		Kind: AuditDebugTunnelClose, MachineID: rec.MachineID, Actor: actor,
		Target: fmt.Sprintf("port=%d", rec.Port), Result: "ok",
		Detail: fmt.Sprintf("tunnel=%s reason=user lived=%s", id, time.Since(rec.CreatedAt).Round(time.Second)),
	})
	c.JSON(http.StatusOK, gin.H{"closed": true})
}

// closeDebugTunnel 是收一条隧道的唯一出口：登记、流、代理连接池三处一起收干净。
// 分散在各处各收一半，早晚会留下一个还能连的地址或一批没人管的 TCP。
func (a *App) closeDebugTunnel(id, reason string) {
	rec, ok := a.tunnelStore.Close(id)
	a.tunnelStreams.Close(id, wire.TunnelCloseGone)
	a.tunnelEdge.forget(id)
	if ok {
		a.announceAppEvent(rec.Owner, "debug", rec.ID)
		a.broadcastDebugClosed(*rec)
	}
	a.log.Debug("调试隧道已关闭", zap.String("tunnel", id), zap.String("reason", reason))
}

// closeMachineDebugTunnels 收掉某台机器名下的全部隧道（机器断线 / 被移除）。
func (a *App) closeMachineDebugTunnels(machineID, reason string) {
	if reason == "machine_offline" && a.tunnelEdge.portHost == "" {
		for _, rec := range a.tunnelStore.ListAll() {
			if rec.MachineID == machineID {
				a.tunnelEdge.forget(rec.ID)
			}
		}
		return
	}
	for _, rec := range a.tunnelStore.CloseMachine(machineID) {
		a.announceAppEvent(rec.Owner, "debug", rec.ID)
		a.tunnelStreams.Close(rec.ID, wire.TunnelCloseGone)
		a.tunnelEdge.forget(rec.ID)
		a.broadcastDebugClosed(rec)
		a.audit.Log(AuditEntry{
			Kind: AuditDebugTunnelClose, MachineID: machineID, Actor: rec.Owner,
			Target: fmt.Sprintf("port=%d", rec.Port), Result: "ok",
			Detail: fmt.Sprintf("tunnel=%s reason=%s lived=%s", rec.ID, reason, time.Since(rec.CreatedAt).Round(time.Second)),
		})
	}
}

// sweepExpiredDebugTunnels 收掉所有到期的隧道。「到期自动关」就落在这里：
// 光让登记失效不够——还在跑的那些流必须一起断，否则一个已经过期的地址还能继续传字节。
func (a *App) sweepExpiredDebugTunnels() int {
	expired := a.tunnelStore.SweepExpired()
	for _, rec := range expired {
		a.announceAppEvent(rec.Owner, "debug", rec.ID)
		a.tunnelStreams.Close(rec.ID, wire.TunnelCloseGone)
		a.tunnelEdge.forget(rec.ID)
		a.broadcastDebugClosed(rec)
		a.audit.Log(AuditEntry{
			Kind: AuditDebugTunnelClose, MachineID: rec.MachineID, Actor: rec.Owner,
			Target: fmt.Sprintf("port=%d", rec.Port), Result: "ok",
			Detail: fmt.Sprintf("tunnel=%s reason=expired lived=%s", rec.ID, rec.ExpiresAt.Sub(rec.CreatedAt).Round(time.Second)),
		})
	}
	return len(expired)
}

// runTunnelSweeper 周期收到期隧道。
func (a *App) runTunnelSweeper(ctx context.Context) {
	if a.cfg.TunnelSweepInterval <= 0 || a.teamPolicy().TeamTunnelDisabled() {
		return
	}
	a.startSBJob(ctx, "sb.tunnel.expiry", nil)
}

func (a *App) tunnelEnterURLAt(rec *tunnelRecord, ticket, path string) string {
	u := a.tunnelBaseURL(rec) + tunnelEnterPath + "?t=" + ticket
	if path != "" {
		u += "&next=" + url.QueryEscape(path)
	}
	return u
}
