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
	OpenURL      string            `json:"openUrl"`             // url + path：复制给别人 / 已有 cookie 时直接进
	EnterURL     string            `json:"enterUrl,omitempty"`  // 只在刚开出来 / 刚领票时给：带一次性票的进入地址
	PlainHttp    bool              `json:"plainHttp,omitempty"` // 团队端口池且 served over http 时为 true，宿主据此放行 http:
	CreatedAt    time.Time         `json:"createdAt"`
	ExpiresAt    time.Time         `json:"expiresAt"`
	// reused 只在服务层内部用：同端口已有隧道被复用，网页接口据此回 200 而不是 201。
	reused bool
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
	if rec.ExternalPort != 0 && a.tunnelEdge != nil && a.tunnelEdge.externalScheme() == "http" {
		v.PlainHttp = true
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
	view, fail := a.openTunnelFor(c.Request.Context(), actor, req, machineID, "user")
	if fail != nil {
		c.JSON(fail.Status, gin.H{"code": fail.Code})
		return
	}
	status := http.StatusCreated
	if view.reused {
		status = http.StatusOK
	}
	c.JSON(status, view)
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
	return a.reissueDebugTunnelTicketBy(ctx, actor, id, path, "user")
}

func (a *App) reissueDebugTunnelTicketBy(ctx context.Context, actor, id, path, by string) (tunnelView, int, string) {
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
			Result: "denied", Detail: "reenter:" + code + " by=" + by})
		return tunnelView{}, http.StatusPaymentRequired, tunnelGateCode(code)
	}
	ticket, ok := a.tunnelStore.IssueTicket(id)
	if !ok {
		return tunnelView{}, http.StatusNotFound, "tunnel.not_found"
	}
	a.audit.Log(AuditEntry{Kind: AuditDebugTunnelOpen, MachineID: rec.MachineID, Actor: actor,
		Target: fmt.Sprintf("port=%d", rec.Port), Result: "ok", Detail: appAuditDetail(ctx, fmt.Sprintf("tunnel=%s reenter by=%s", rec.ID, by))})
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
	view, fail := a.renewTunnelFor(c.Request.Context(), webActor(c), c.Param("tunnelId"), "user")
	if fail != nil {
		c.JSON(fail.Status, gin.H{"code": fail.Code})
		return
	}
	c.JSON(http.StatusOK, view)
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
	if fail := a.closeTunnelFor(c.Request.Context(), webActor(c), c.Param("tunnelId"), "user"); fail != nil {
		// 不区分「不存在」与「不是你的」：别人的隧道存不存在不该由这里泄露。
		c.JSON(fail.Status, gin.H{"code": fail.Code})
		return
	}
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
