package relay

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/lumenlanai/kite/notify"
	"github.com/lumenlanai/kite/wire"
)

// 分类能力在 REST / WS / SSE 使用同一协商参数，不从 UA 或产品身份猜客户端版本。
// 未声明的旧网页、App 与语音助手设备继续看到原四类；只有传输视图降级，落库和权限不变。
func wantsSessionNotifications(c *gin.Context) bool {
	for _, cat := range strings.Split(c.Query("notificationCategories"), ",") {
		if strings.TrimSpace(cat) == "session" {
			return true
		}
	}
	return c.Query("category") == "session"
}

func (a *App) notificationQueryCategory(c *gin.Context) notify.Category {
	cat := a.normalizeNotifyCategory(c.Query("category"))
	if cat == notify.CategorySystem && !wantsSessionNotifications(c) {
		return notify.CategoryLegacySystem
	}
	return cat
}

func notificationUnreadView(u wire.NotificationUnread, sessionCategory bool) wire.NotificationUnread {
	if sessionCategory {
		return u
	}
	cats := make(map[string]int, len(u.ByCategory))
	for cat, n := range u.ByCategory {
		if cat == "session" {
			cat = "system"
		}
		cats[cat] += n
	}
	u.ByCategory = cats
	return u
}

// 保留未识别字段；投影不修改持久流日志、原帧或同账号其他连接的分类视图。
func notificationPayloadView(rules notify.Rules, typ wire.Type, payload json.RawMessage, sessionCategory bool) json.RawMessage {
	if (sessionCategory && typ != wire.TypeNotificationNew) || (typ != wire.TypeNotificationNew && typ != wire.TypeNotificationUnread && typ != wire.TypeNotificationRead) {
		return payload
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(payload, &fields) != nil || fields == nil {
		return payload
	}
	changed := false
	switch typ {
	case wire.TypeNotificationNew:
		// Already persisted frames can predate the top-level target contract.
		var nested map[string]json.RawMessage
		if json.Unmarshal(fields["payload"], &nested) == nil && nested["target"] != nil {
			var id, notifType string
			_ = json.Unmarshal(fields["id"], &id)
			_ = json.Unmarshal(fields["notifType"], &notifType)
			target, publicPayload := rules.PublicTarget(notifType, id, fields["payload"])
			fields["target"], _ = json.Marshal(target)
			fields["payload"] = publicPayload
			changed = true
		}
		var cat string
		if !sessionCategory && json.Unmarshal(fields["category"], &cat) == nil && cat == "session" {
			fields["category"] = json.RawMessage(`"system"`)
			changed = true
		}
	case wire.TypeNotificationUnread:
		var u wire.NotificationUnread
		if json.Unmarshal(payload, &u) != nil {
			return payload
		}
		if _, ok := u.ByCategory["session"]; !ok {
			return payload
		}
		categories, err := json.Marshal(notificationUnreadView(u, false).ByCategory)
		if err != nil {
			return payload
		}
		fields["byCategory"] = categories
		changed = true
	case wire.TypeNotificationRead:
		if unread, ok := fields["unread"]; ok {
			view := notificationPayloadView(rules, wire.TypeNotificationUnread, unread, false)
			if string(view) != string(unread) {
				fields["unread"] = view
				changed = true
			}
		}
	}
	if !changed {
		return payload
	}
	encoded, err := json.Marshal(fields)
	if err != nil {
		return payload
	}
	return encoded
}

// 小批量保留旧端逐 ID 兼容；超过阈值只发刷新提示与权威计数，避免挤爆共享 WS 控制面。
func (a *App) pushNotificationReadIDs(ctx context.Context, actor string, ids []string) {
	unlock := a.lockNotificationStream(actor)
	unread := a.combinedUnread(ctx, actor)
	// 64 格队列还承载审批与会话态；通知单次最多占 9 格，与未读总量无关。
	states := make([]wire.NotificationReadState, 0, 8)
	if len(ids) > 8 {
		states = append(states, wire.NotificationReadState{ChangeID: uuid.NewString(), Target: "notification", Refresh: true, Unread: unread})
	} else {
		for _, id := range ids {
			states = append(states, wire.NotificationReadState{ChangeID: uuid.NewString(), Target: "notification", ID: id, Unread: unread})
		}
	}
	frames := make([]wire.Frame, 0, len(states)+1)
	for _, state := range states {
		_ = a.recordNotificationStream(ctx, actor, wire.TypeNotificationRead, "", state)
		if frame, err := wire.NewFrame(wire.TypeNotificationRead, state); err == nil {
			frames = append(frames, frame)
		}
	}
	_ = a.recordNotificationStream(ctx, actor, wire.TypeNotificationUnread, "", unread)
	if frame, err := wire.NewFrame(wire.TypeNotificationUnread, unread); err == nil {
		frames = append(frames, frame)
	}
	unlock()
	if a.hub != nil {
		for _, conn := range a.hub.snapshotWebs() {
			if conn.actor != actor {
				continue
			}
			for _, frame := range frames {
				if len(ids) > 8 {
					conn.enqueueNotificationHint(frame)
				} else {
					conn.enqueue(frame)
				}
			}
		}
	}
}
