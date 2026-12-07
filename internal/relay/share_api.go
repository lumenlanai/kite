package relay

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/wire"
)

// 机器分享 HTTP 控制面（降级 B）。owner 守门 = sharer 必须 = OwnerOf(machineID)；
// 承接键 = phone（被邀请者首登当下 /v1/me 返回 user_id 认领）；付费门控 + 限频 + 去重 + 封顶。

// ── 请求 / 响应体 ──

type TeamCreateShareRequest struct {
	GranteeMemberID string       `json:"granteeMemberId"`
	Scope           MachineScope `json:"scope"`
}

type createShareRequest struct {
	Phone      string   `json:"phone"`
	Agents     []string `json:"agents"`
	Workspaces []string `json:"workspaces"`
	ExpiresIn  string   `json:"expiresIn"` // "" | 7d | 30d | 自定义 Go duration（如 168h）；空=永久
}

type shareInviteLinkResp = ext.ShareInviteLinkResp

// postCreateShare 发起分享：owner 守门 + 付费门控 + 限频 + 去重 + 封顶 → 建 pending grant
// + 邀请链接（明文只此一次返回）。降级 B 下无法即时反查注册状态（P0-B2 诚实），统一走 pending + 承接。
func (a *App) postCreateShare(c *gin.Context) {
	machineID := c.Param("id")
	actor := webActor(c)

	// ① owner 守门：sharer 必须 = OwnerOf(machineID)（非 owner / 被分享者再分享 → 403，AC-4）。
	if !a.guardShareSharer(c, machineID, actor) {
		return
	}
	if a.hasTeamPolicy() {
		a.postCreateTeamShare(c, machineID, actor)
		return
	}
	// ① .5  操作密码门：发起分享把机器控制权授予他人、是高危动作 → 未在放行窗口内 →
	// 401 op_password_required（前端弹设置/校验、通过后重发）。**在建 grant / 出邀请卡之前**，401 时零副作用可安全重放。
	if !a.requireOpPassword(c, actor) {
		return
	}
	// ② 创建分享前检查版本策略（AC-14）。
	if !a.allowHTTP(c, ext.GateShareCreate, actor, "") {
		return
	}

	var req createShareRequest
	if c.Request.ContentLength != 0 {
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "请求体格式错误"})
			return
		}
	}
	phone := normalizePhone(req.Phone)
	if !isLikelyMobile(phone) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请输入有效的 11 位手机号"})
		return
	}
	// ③ 去重（AC-13）：同机 + 同号已有未终态 grant → 拒（防重复分享 / 探测放大）。
	if _, dup := a.shares.PendingGrantForMachinePhone(machineID, phone); dup {
		c.JSON(http.StatusConflict, gin.H{"error": "该手机号已被分享此机器（请在「我分享出去的」里管理）"})
		return
	}
	// ④ pending 封顶（AC-13）：单分享者 pending 邀请数封顶，防垃圾农场。
	if cap := a.cfg.SharePendingCap; cap > 0 && a.shares.CountPendingBySharer(actor) >= cap {
		c.JSON(http.StatusTooManyRequests, gin.H{"error": "待承接的分享过多，请先撤回部分后再分享"})
		return
	}

	scope := MachineScope{Agents: normalizeList(req.Agents), Workspaces: normalizeList(req.Workspaces)}
	var expiresAt *time.Time
	if d := parseShareExpiry(req.ExpiresIn); d > 0 {
		t := time.Now().Add(d)
		expiresAt = &t
	}
	// best-effort 捕获分享者手机号（供 grantee 徽标「来自 xxx」，AC-22）：失败 → 空，徽标回落「来自分享」。
	sharerPhone := ""
	if prof := a.fetchAccountProfile(c.Request.Context(), webBearerToken(c)); prof != nil {
		sharerPhone = prof.Phone
	}

	grant := ShareGrant{
		ID:            newShareID(),
		MachineID:     machineID,
		SharerAccount: actor,
		SharerPhone:   sharerPhone,
		GranteePhone:  phone,
		Scope:         scope,
		Status:        ShareStatusPending,
		ExpiresAt:     expiresAt,
		CreatedAt:     time.Now(),
	}
	if err := a.shares.SaveGrant(c.Request.Context(), grant); err != nil {
		a.log.Warn("share: 建 grant 失败", zap.Error(err))
		c.JSON(http.StatusInternalServerError, gin.H{"error": "建分享失败"})
		return
	}
	a.audit.Log(AuditEntry{Kind: AuditMachineShare, MachineID: machineID, Actor: actor,
		Detail: "share → " + maskPhone(phone) + " " + scopeDetail(scope)})

	// 邀请链接（明文只此一次返回）。
	link, err := a.mintInvite(c.Request.Context(), grant)
	if err != nil {
		a.log.Warn("share: 建邀请链接失败", zap.Error(err))
		c.JSON(http.StatusInternalServerError, gin.H{"error": "建邀请链接失败"})
		return
	}
	a.broadcastFleet()
	c.JSON(http.StatusOK, link)
}

func (a *App) postCreateTeamShare(c *gin.Context, machineID, actor string) {
	var req TeamCreateShareRequest
	if !bindTeamJSON(c, &req) {
		return
	}
	grantee := strings.TrimSpace(req.GranteeMemberID)
	if grantee == "" || grantee == actor {
		teamAuthError(c, http.StatusBadRequest, "invalid_arguments")
		return
	}
	ctx := c.Request.Context()
	reason, err := a.teamPolicy().TeamShareReason(ctx, actor, grantee)
	if err != nil {
		a.teamPolicy().TeamManagementError(c, err)
		return
	}
	switch reason {
	case "not_same_team":
		teamAuthError(c, http.StatusForbidden, "team_share_cross_team")
		return
	case "grantee_disabled", "owner_disabled":
		teamAuthError(c, http.StatusForbidden, "team_member_disabled")
		return
	}
	now := time.Now()
	scope := MachineScope{Agents: normalizeList(req.Scope.Agents), Workspaces: normalizeList(req.Scope.Workspaces)}
	grant, created, err := a.shares.saveTeamGrant(ctx, ShareGrant{
		ID: newShareID(), MachineID: machineID, SharerAccount: actor, GranteeAccount: grantee,
		Scope: scope, Status: ShareStatusActive, CreatedAt: now, AcceptedAt: &now,
	})
	if err != nil {
		a.teamPolicy().TeamManagementError(c, err)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
		a.logAudit(c, AuditEntry{Kind: "team.share.create", Actor: actor, MachineID: machineID, Target: grant.ID})
		a.broadcastFleet()
	}
	c.JSON(status, grant)
}

// mintInvite 为 grant 铸一枚邀请链接（撤旧 + 建新），返回明文链接（DB 只存 hash）。
func (a *App) mintInvite(ctx context.Context, grant ShareGrant) (shareInviteLinkResp, error) {
	ttl := a.cfg.ShareInviteTTL
	if ttl <= 0 {
		ttl = 7 * 24 * time.Hour
	}
	plain := newShareToken()
	expires := time.Now().Add(ttl)
	in := ShareInvite{
		TokenHash:     hashShareToken(plain),
		ShareID:       grant.ID,
		SharerAccount: grant.SharerAccount,
		GranteePhone:  grant.GranteePhone,
		ExpiresAt:     expires,
		MaxUses:       1,
		CreatedAt:     time.Now(),
	}
	if err := a.shares.SaveInvite(ctx, in); err != nil {
		return shareInviteLinkResp{}, err
	}
	a.audit.Log(AuditEntry{Kind: AuditShareInvite, MachineID: grant.MachineID, Actor: grant.SharerAccount,
		Detail: "invite → " + maskPhone(grant.GranteePhone)})
	// 邀请链接指向 relay 自身的**分享卡片落地页** `<relayBase>/i/<token>`（[真机反馈：微信分享卡片]）：
	// 该落地页服务端渲染 per-token OG 标签，微信贴链接即出带机器名的卡片，真人打开再跳 SPA 承接页。
	// 回落：未配 relay 自身 base → 退回 web 控制台直链 `<webApp>/invite/<token>`（无卡片但可承接）；
	// 再空 → 相对路径（前端 absoluteInviteUrl 自拼源）。
	relayBase := strings.TrimRight(a.cfg.InstallBaseURL, "/")
	webBase := strings.TrimRight(a.cfg.WebAppBaseURL, "/")
	var url string
	switch {
	case relayBase != "":
		url = relayBase + "/i/" + plain
	case webBase != "":
		url = webBase + "/invite/" + plain
	default:
		url = "/invite/" + plain
	}
	return shareInviteLinkResp{
		ShareID:     grant.ID,
		InviteURL:   url,
		PhoneMasked: maskPhone(grant.GranteePhone),
		ExpiresAt:   expires.Format(time.RFC3339),
	}, nil
}

// deleteShare 撤销分享（AC-10）：revoked + **立即断连 grantee 在该机活跃会话** + 撤其邀请链接。
// pending（未承接）走此路即「撤回邀请」；active 走此路即「撤销」+ 断连。
func (a *App) deleteShare(c *gin.Context) {
	id := c.Param("id")
	actor := webActor(c)
	//  撤分享不设操作密码门（经用户确认）：owner 守门足够——撤分享是「收回自己给出的
	// 授权」（防御性、非破坏用户自有资产），不像删机器/发起分享/删档那样需二次确认。原 TOTP step-up 门已摘除。
	grant, ok := a.shares.GetGrant(id)
	if !ok || (!isDevEscapeActor(actor) && grant.SharerAccount != actor) {
		c.JSON(http.StatusNotFound, gin.H{"error": "分享不存在"})
		return
	}
	// 邀请链接先撤：撤不掉就整件事报失败、什么都不动，用户重试即可。
	// 放在 grant 置 revoked 之前——置了之后 grant 就不在内存索引里，重试会得到 404，链接却可能还留着。
	if err := a.revokeInvitesForShare(c.Request.Context(), id); err != nil {
		a.log.Warn("share: 撤销分享时撤邀请链接失败", zap.String("share", id), zap.Error(err))
		c.JSON(http.StatusInternalServerError, gin.H{"error": "撤销失败：邀请链接没能撤掉，请重试"})
		return
	}
	// Serialize with claims and read the latest binding, not the snapshot from
	// before invite revocation. Remove authorization durably before disconnecting.
	grant, changed, err := a.shares.MutateGrant(c.Request.Context(), id, func(current *ShareGrant) bool {
		current.Status, current.Revoked = ShareStatusRevoked, true
		return true
	})
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "撤销失败"})
		return
	}
	if !changed {
		c.JSON(http.StatusNotFound, gin.H{"error": "分享不存在"})
		return
	}
	if grant.GranteeAccount != "" {
		a.disconnectGranteeSessions(grant.MachineID, grant.GranteeAccount, "share_revoked")
	}
	a.viewers.syncAll()
	entry := AuditEntry{Kind: AuditMachineUnshare, MachineID: grant.MachineID, Actor: actor,
		Target: id, Result: "ok", Detail: "unshare " + maskPhone(grant.GranteePhone)}
	if a.hasTeamPolicy() {
		entry.Kind, entry.Detail = "team.share.revoke", ""
	}
	a.logAudit(c, entry)
	a.broadcastFleet() // grantee 侧机器消失
	c.JSON(http.StatusOK, gin.H{"revoked": true})
}

// patchShare 改 scope：就地重过滤——effectiveScope 下一次操作即取新 scope（收紧新操作）。
func (a *App) patchShare(c *gin.Context) {
	id := c.Param("id")
	actor := webActor(c)
	grant, ok := a.shares.GetGrant(id)
	if !ok || (!isDevEscapeActor(actor) && grant.SharerAccount != actor) {
		c.JSON(http.StatusNotFound, gin.H{"error": "分享不存在"})
		return
	}
	var req struct {
		Agents     *[]string `json:"agents"`
		Workspaces *[]string `json:"workspaces"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求体无效"})
		return
	}
	grant, changed, err := a.shares.MutateGrant(c.Request.Context(), id, func(current *ShareGrant) bool {
		if req.Agents != nil {
			current.Scope.Agents = normalizeList(*req.Agents)
		}
		if req.Workspaces != nil {
			current.Scope.Workspaces = normalizeList(*req.Workspaces)
		}
		return true
	})
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "保存分享范围失败"})
		return
	}
	if !changed {
		c.JSON(http.StatusNotFound, gin.H{"error": "分享不存在"})
		return
	}
	if a.hasTeamPolicy() {
		a.logAudit(c, AuditEntry{Kind: "team.share.update", MachineID: grant.MachineID, Actor: actor, Target: grant.ID})
	} else {
		a.audit.Log(AuditEntry{Kind: AuditMachineShare, MachineID: grant.MachineID, Actor: actor,
			Detail: "rescope " + maskPhone(grant.GranteePhone) + " " + scopeDetail(grant.Scope)})
	}
	a.broadcastFleet() // grantee 侧 scope 视图重投影
	a.viewers.syncAll()
	c.JSON(http.StatusOK, gin.H{"scope": grant.Scope})
}

// getOutgoingShares 「我分享出去的」管理面数据（AC-25）：分享给谁 / scope / 状态（含 pending
// 未承接）/ 活跃会话 / 本月 relay 流量。LLM token 用量诚实标注前端不提供（kite 不计 LLM 花费）。
func (a *App) getOutgoingShares(c *gin.Context) {
	actor := webActor(c)
	grants := a.shares.GrantsBySharer(actor)
	ctx := c.Request.Context()
	traffic := map[string]int64{}
	rows, err := a.queryTrafficByOwner(ctx, ext.CurrentTrafficPeriod(), actor)
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "流量用量暂不可用，请稍后重试"})
		return
	}
	for _, r := range rows {
		traffic[r.MachineID] += r.Down + r.Up
	}
	out := make([]gin.H, 0, len(grants))
	for _, g := range grants {
		active := 0
		if g.GranteeAccount != "" {
			for _, sid := range a.sessions.RunningByMachine(g.MachineID) {
				if sess, ok := a.sessions.Get(sid); ok && sess.StartedBy == g.GranteeAccount {
					active++
				}
			}
		}
		item := gin.H{
			"id":            g.ID,
			"machineId":     g.MachineID,
			"machineLabel":  a.machineLabel(g.MachineID),
			"phoneMasked":   maskPhone(g.GranteePhone),
			"claimed":       g.GranteeAccount != "",
			"scope":         g.Scope,
			"status":        g.Status,
			"activeSession": active,
			"trafficBytes":  traffic[g.MachineID],
			"expiresAt":     g.ExpiresAt,
			"createdAt":     g.CreatedAt,
		}
		if a.hasTeamPolicy() {
			reason, err := a.teamPolicy().TeamShareReason(ctx, g.SharerAccount, g.GranteeAccount)
			if err != nil {
				a.teamPolicy().TeamManagementError(c, err)
				return
			}
			item["suspendedReason"] = reason
		}
		out = append(out, item)
	}
	c.JSON(http.StatusOK, gin.H{"shares": out})
}

// getIncomingShares 「分享给我的」+ **自动承接**：调 /v1/me 拿本人 phone → 匹配
// pending grant（承接键 = 首登当下 user_id = JWT sub）认领回填 → 列出对我可见的 active 分享。web 加载即调。
func (a *App) getIncomingShares(c *gin.Context) {
	actor := webActor(c)
	ctx := c.Request.Context()
	if !a.hasTeamPolicy() && !isDevEscapeActor(actor) {
		if prof := a.fetchAccountProfile(ctx, webBearerToken(c)); prof != nil {
			a.claimPendingByPhone(ctx, actor, prof.Phone)
		}
	}
	out := make([]gin.H, 0)
	for mid := range a.shares.MachineIDsForGrantee(actor) {
		g, ok := a.shares.ActiveGrant(actor, mid)
		if !ok {
			continue
		}
		item := gin.H{
			"id":           g.ID,
			"machineId":    mid,
			"machineLabel": a.machineLabel(mid),
			"sharerMasked": maskPhone(g.SharerPhone), // 「来自 138****8888」徽标（best-effort，空 → 前端回落「来自分享」）
			"scope":        g.Scope,
		}
		if a.hasTeamPolicy() {
			reason, err := a.teamPolicy().TeamShareReason(ctx, g.SharerAccount, g.GranteeAccount)
			if err != nil {
				a.teamPolicy().TeamManagementError(c, err)
				return
			}
			item["suspendedReason"] = reason
		}
		out = append(out, item)
	}
	c.JSON(http.StatusOK, gin.H{"shares": out})
}

// claimPendingByPhone 认领某手机号下全部 pending grant（承接键 = claimer = 首登 user_id）。
func (a *App) claimPendingByPhone(ctx context.Context, claimer, phone string) {
	phone = normalizePhone(phone)
	pending := a.shares.PendingGrantsByPhone(phone)
	if len(pending) == 0 {
		return
	}
	now := time.Now()
	changed := false
	for _, g := range pending {
		claimed, ok, err := a.shares.ClaimGrant(ctx, g.ID, claimer, now)
		if err != nil {
			a.log.Warn("share: claim persistence failed", zap.String("share", g.ID), zap.Error(err))
			continue
		}
		if !ok {
			continue
		}
		g = claimed
		// Account binding is immutable after claim; a failed invitation revocation cannot rebind it.
		if err := a.revokeInvitesForShare(ctx, g.ID); err != nil {
			a.log.Warn("share: 承接后撤邀请链接失败", zap.String("share", g.ID), zap.Error(err))
		}
		a.audit.Log(AuditEntry{Kind: AuditShareAccept, MachineID: g.MachineID, Actor: claimer,
			Detail: "accept share " + g.ID})
		changed = true
	}
	if changed {
		a.broadcastFleet()
	}
}

// ── 辅助 ──

// guardShareSharer owner 守门：sharer 必须 = OwnerOf(machineID)（非 owner / 被分享者再分享 → 403，AC-4）。
// 复用 guardMachineOwner 同口径（dev 逃生放行；无主机器放行——无主机器无从分享但不在此拦死）。
func (a *App) guardShareSharer(c *gin.Context, machineID, actor string) bool {
	if isDevEscapeActor(actor) {
		return true
	}
	owner, ok, ownerErr := lookupMachineOwner(a.authn, machineID)
	if ownerErr != nil {
		a.log.Warn("share: 机器归属校验暂不可用", zap.String("machine", machineID), zap.Error(ownerErr))
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "机器归属校验暂不可用，请稍后重试"})
		return false
	}
	if !ok || owner != actor {
		a.log.Warn("share: 拒绝非 owner 分享 / 再分享",
			zap.String("machine", machineID), zap.String("actor", actor))
		c.JSON(http.StatusForbidden, gin.H{"error": "只有机器拥有者可以分享此机器"})
		return false
	}
	return true
}

// disconnectGranteeSessions 立即断连 grantee 在某机的活跃会话（撤销 / 到期 / 挂起用，AC-10/AC-11）：
// 遍历 RunningByMachine 过滤 StartedBy==grantee → kill 下行 daemon + 定向通知 grantee web。
func (a *App) disconnectGranteeSessions(machineID, grantee, reason string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, sid := range a.sessions.RunningByMachine(machineID) {
		sess, ok := a.sessions.Get(sid)
		if ok {
			a.revokeSessionDeliveries(ctx, sess, grantee)
		}
		if !ok || sess.StartedBy != grantee {
			continue
		}
		a.killDaemonSession(machineID, sid)
		a.audit.Log(AuditEntry{Kind: AuditSessionKill, MachineID: machineID, SessionID: sid,
			Actor: "system", Detail: reason})
	}
	a.notifyActor(grantee, wire.SessionError{
		MachineID: machineID, Code: reason, Message: "分享已被收回：你对该机器的访问已结束。",
	})
}

// notifyActor 定向给某 account 推一条 session.error（globalError 横幅）。
func (a *App) notifyActor(account string, ev wire.SessionError) {
	account = strings.TrimSpace(account)
	if account == "" {
		return
	}
	ef, err := wire.NewFrame(wire.TypeSessionError, ev)
	if err != nil {
		return
	}
	a.hub.BroadcastFiltered(ef, func(act string) bool { return strings.TrimSpace(act) == account })
}

// revokeInvitesForShare 撤某分享的全部邀请链接（承接 / 撤销 / 重发时调）。
// 读不出邀请、或任何一枚没写成，都返回错误：调用方不能把「没撤成」说成「已撤销」。
// 某一枚写失败时仍会继续撤剩下的，已经撤掉的不回滚。
func (a *App) revokeInvitesForShare(ctx context.Context, shareID string) error {
	invites, err := a.shares.InvitesForShare(ctx, shareID)
	if err != nil {
		return fmt.Errorf("读取分享邀请失败：%w", err)
	}
	var failures []error
	for _, in := range invites {
		if in.Revoked {
			continue
		}
		in.Revoked = true
		if err := a.shares.SaveInvite(ctx, in); err != nil {
			failures = append(failures, err)
		}
	}
	if len(failures) > 0 {
		return fmt.Errorf("撤销分享邀请失败（%d 枚未写成）：%w", len(failures), errors.Join(failures...))
	}
	return nil
}

// machineLabel 解析机器显示名（DisplayName||Hostname||id），分享面板列用。
func (a *App) machineLabel(machineID string) string {
	if m, ok := a.registry.Get(machineID); ok {
		if m.DisplayName != "" {
			return m.DisplayName
		}
		if m.Hostname != "" {
			return m.Hostname
		}
	}
	return machineID
}

// parseShareExpiry 解析有效期：7d/30d 快捷 + 任意 Go duration；空 / 0 / 永久 → 0（无到期）。
func parseShareExpiry(s string) time.Duration {
	s = strings.TrimSpace(strings.ToLower(s))
	switch s {
	case "", "0", "永久", "forever", "never":
		return 0
	case "7d":
		return 7 * 24 * time.Hour
	case "30d":
		return 30 * 24 * time.Hour
	}
	if d, err := time.ParseDuration(s); err == nil && d > 0 {
		return d
	}
	return 0
}

// runShareExpirySweeper 周期核对授权有效期和分享者的当前策略。
func (a *App) runShareExpirySweeper(ctx context.Context) {
	if a.cfg.ShareExpirySweepInterval <= 0 {
		return
	}
	a.startSBJob(ctx, "sb.share.expiry", nil)
}

// sweepShares 跑一轮分享对账。
func (a *App) sweepShares(ctx context.Context) {
	if a.shares == nil {
		return
	}
	now := time.Now()
	changed := false
	labels := a.gateAuditText()
	shareBlocked := map[string]bool{} // 每轮每个分享者只求值一次
	isShareBlocked := func(sharer string) bool {
		if v, ok := shareBlocked[sharer]; ok {
			return v
		}
		v := a.gateProvider().Check(ctx, ext.GateShareKeep, sharer, "", "") != nil
		shareBlocked[sharer] = v
		return v
	}
	for _, snapshot := range a.shares.LiveGrantsSnapshot() {
		// Policy evaluation is outside the store lock; only the current grant
		// may be changed after it completes. A revoked share must never be revived.
		expired := false
		if snapshot.ExpiresAt == nil || !now.After(*snapshot.ExpiresAt) {
			expired = isShareBlocked(snapshot.SharerAccount)
		}
		var reason, detail string
		var kind AuditKind
		g, updated, err := a.shares.MutateGrant(ctx, snapshot.ID, func(current *ShareGrant) bool {
			switch {
			case current.ExpiresAt != nil && now.After(*current.ExpiresAt):
				current.Status = ShareStatusExpired
				reason, detail, kind = "share_expired", "expired ", AuditShareExpire
			case expired && current.Status == ShareStatusActive:
				current.Status = ShareStatusSuspended
				reason, detail, kind = "share_suspended", labels.Suspended, AuditMachineUnshare
			case !expired && current.Status == ShareStatusSuspended:
				current.Status = ShareStatusActive
				detail, kind = labels.Resumed, AuditMachineShare
			default:
				return false
			}
			return true
		})
		if err != nil {
			a.log.Warn("share: 分享状态更新失败", zap.String("share", snapshot.ID), zap.Error(err))
			continue
		}
		if !updated {
			continue
		}
		if reason != "" && g.GranteeAccount != "" {
			a.disconnectGranteeSessions(g.MachineID, g.GranteeAccount, reason)
		}
		a.audit.Log(AuditEntry{Kind: kind, MachineID: g.MachineID, Actor: g.SharerAccount, Detail: detail + maskPhone(g.GranteePhone)})
		changed = true
	}
	if changed {
		a.broadcastFleet()
	}
}
