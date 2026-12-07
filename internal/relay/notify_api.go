package relay

import (
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/notify"
	"github.com/lumenlanai/kite/wire"
)

// 通知中心 REST。owner 守门：actor = resolveWebActor，所有读写都按 account_id=actor 隔离；
// 越权读 / 写他人通知一律 404（不泄露存在性，对齐 archive 守门红线）。审计写始终落库、只 gate 读。

func notifyUnavailable() error {
	return notify.Unavailable()
}

// ── 通知读 / 标已读 / 操作 ──

// getNotifications GET /v1/notifications?category=&cursor= ——某分类（空=全部）的通知，游标分页。
func (a *App) getNotifications(c *gin.Context) {
	actor, err := a.resolveWebActor(c)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	if a.notifyCenter != nil {
		a.notifyCenter.ServeNotification(c, actor, "list")
		return
	}
	if a.notifyStore == nil {
		c.JSON(http.StatusOK, gin.H{"notifications": []notify.Notification{}})
		return
	}
	cat := a.notificationQueryCategory(c)
	center, ok := a.notifyStore.(notify.LocalCenterStore)
	if !ok {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "notify.unavailable"})
		return
	}
	items, err := center.List(c.Request.Context(), actor, cat, strings.TrimSpace(c.Query("cursor")), 50)
	if err != nil {
		// 查询失败回 500（不把 DB 抖动伪装成「暂无通知」空集——违 G1 + 与另一条独立查询的未读角标矛盾）。
		// web loadActive 进 catch 显错误态。notifyStore==nil（子系统未装配 ≠ 查询失败）仍走上面的空集 200。
		a.log.Warn("通知：列表查询失败", zap.String("account", actor), zap.Error(err))
		c.JSON(http.StatusInternalServerError, gin.H{"error": "加载失败"})
		return
	}
	next := ""
	if len(items) == 50 {
		next = items[len(items)-1].ID
	}
	for i := range items {
		target, payload := a.noticeRules.PublicTarget(items[i].Type, items[i].ID, items[i].Payload)
		items[i].Target, items[i].Payload = &target, payload
		normalizeHistoricalBlockedNotification(&items[i])
		a.presentLegacyShare(&items[i])
		if !wantsSessionNotifications(c) && items[i].Category == notify.CategorySession {
			items[i].Category = notify.CategorySystem
		}
	}
	c.JSON(http.StatusOK, gin.H{"notifications": items, "nextCursor": next})
}

// getUnreadCount GET /v1/notifications/unread-count —— 权威未读计数（个人 + 命中公告，DB 权威）。
func (a *App) getUnreadCount(c *gin.Context) {
	actor, err := a.resolveWebActor(c)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	if a.notifyCenter != nil {
		a.notifyCenter.ServeNotification(c, actor, "count")
		return
	}
	c.JSON(http.StatusOK, notificationUnreadView(a.combinedUnread(c.Request.Context(), actor), wantsSessionNotifications(c)))
}

// postNotificationRead POST /v1/notifications/:id/read —— 标某条已读（owner 守门：非本人此条 → 404）。
func (a *App) postNotificationRead(c *gin.Context) {
	actor, err := a.resolveWebActor(c)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	if a.notifyCenter != nil {
		a.notifyCenter.ServeNotification(c, actor, "read")
		return
	}
	if a.notifyStore == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "通知不存在"})
		return
	}
	id := c.Param("id")
	// 先确认归属（owner 守门，越权 404 不泄露存在性，对齐 archive）。
	if _, ok, err := a.notifyStore.Get(c.Request.Context(), actor, id); err != nil || !ok {
		c.JSON(http.StatusNotFound, gin.H{"error": "通知不存在"})
		return
	}
	if _, err := a.notifyStore.MarkRead(c.Request.Context(), actor, id); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "标记失败"})
		return
	}
	a.pushNotificationReadState(c.Request.Context(), actor, wire.NotificationReadState{
		Target: "notification", ID: id,
	})
	c.JSON(http.StatusOK, gin.H{"read": true})
}

// postNotificationsReadAll POST /v1/notifications/read-all?category= —— 全部 / 本类已读。
func (a *App) postNotificationsReadAll(c *gin.Context) {
	actor, err := a.resolveWebActor(c)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	if a.notifyCenter != nil {
		a.notifyCenter.ServeNotification(c, actor, "read-all")
		return
	}
	if a.notifyStore == nil {
		c.JSON(http.StatusOK, gin.H{"marked": 0})
		return
	}
	center, ok := a.notifyStore.(notify.LocalCenterStore)
	if !ok {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "notify.unavailable"})
		return
	}
	cat := a.notificationQueryCategory(c)
	if cat == notify.CategorySession || cat == notify.CategorySystem || cat == notify.CategoryLegacySystem {
		ids, err := center.MarkAllReadIDs(c.Request.Context(), actor, cat)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "标记失败"})
			return
		}
		a.pushNotificationReadIDs(c.Request.Context(), actor, ids)
		c.JSON(http.StatusOK, gin.H{"marked": len(ids)})
		return
	}
	n, err := center.MarkAllRead(c.Request.Context(), actor, cat)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "标记失败"})
		return
	}
	a.pushNotificationReadState(c.Request.Context(), actor, wire.NotificationReadState{
		Target: "notification", All: true, Category: string(cat),
	})
	c.JSON(http.StatusOK, gin.H{"marked": n})
}

// notifyActionRequest 是操作型通知的处理请求体（accept / dismiss）。
type notifyActionRequest = ext.NotifyActionRequest

// postNotificationAction POST /v1/notifications/:id/action —— 操作型通知行内 CTA（accept / dismiss）。
// 处理后转灰态**不消失**（留痕、不删数据，红线）；share.granted accept → 调接受动作桩（真 grant 由 接齐）。
func (a *App) postNotificationAction(c *gin.Context) {
	actor, err := a.resolveWebActor(c)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	// 待看记录（vw_）不是通知，notify 模式里根本没有对应的业务通知：分派放在最前面，先于 proxyPlatformNotify。
	if isViewRef(c.Param("id")) {
		a.postNotificationActionOnView(c, actor)
		return
	}
	if a.notifyCenter != nil {
		a.notifyCenter.ServeNotification(c, actor, "action")
		return
	}
	if a.notifyStore == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "通知不存在"})
		return
	}
	var req notifyActionRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求体无效"})
		return
	}
	var st notify.ActionState
	switch strings.TrimSpace(req.Action) {
	case "accept":
		st = notify.ActionAccepted
	case "dismiss":
		st = notify.ActionDismissed
	default:
		c.JSON(http.StatusBadRequest, gin.H{"error": "action 仅支持 accept / dismiss"})
		return
	}
	// owner 守门 + 取详情（历史分享只做只读映射）。
	n, ok, err := a.notifyStore.Get(c.Request.Context(), actor, c.Param("id"))
	if err != nil || !ok {
		c.JSON(http.StatusNotFound, gin.H{"error": "通知不存在"})
		return
	}
	// 第二步数据合并之前留下的调试页通知：已被新机制取代，任何动作一律 410（不发票、不结算、不翻状态）。
	if n.Type == notify.TypeDebugTunnelAsk {
		c.JSON(http.StatusGone, gin.H{"error": "ask.superseded"})
		return
	}
	if n.Type == notify.TypeShareGranted {
		a.legacyShareAction(c, actor, n.Payload)
		return
	}
	if _, err := a.notifyStore.SetActionState(c.Request.Context(), actor, n.ID, st); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "处理失败"})
		return
	}
	// 处理即视为已读（角标 -1），但卡片留痕不删。
	_, _ = a.notifyStore.MarkRead(c.Request.Context(), actor, n.ID)
	a.pushNotificationReadState(c.Request.Context(), actor, wire.NotificationReadState{
		Target: "notification", ID: n.ID,
	})
	c.JSON(http.StatusOK, gin.H{"actionState": string(st)})
}

// ── 系统公告 ──

// ── 运营 admin──

// normalizeNotifyCategory 归一查询 / 请求的分类参数（非法 → 空 = 全部 / 默认）。
func (a *App) normalizeNotifyCategory(s string) notify.Category {
	cat := notify.Category(strings.TrimSpace(s))
	if cat == "" || a.noticeRules.ValidCategory(cat) {
		return cat
	}
	return ""
}
