package relay

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

// 通知推送流：GET /v1/notifications/stream。
//
// 🔴 它是**只读**的：只推通知中心那三种帧（notification.new / unread-count / read-state），
// 载荷与 WS 上推的逐字相同（internal/wire/notify.go），没有任何入站帧、也不承载任何控制帧。
//
// 为什么不直接让调用方连 WS：/v1/web/connect 的授权是连接级的（kite:ws.connect），连上之后帧级
// 只按账号守门——拿到它就等于能在这个账号的机器上开会话、敲键、批准。一个只想「有提醒就告诉我」
// 的调用方不该为此拿到整机控制。这条流只要 kite:notifications.read，与 GET /v1/notifications 同一档。
//
// 与 WS 的关系：同一处产生（PushNew / RefreshUnread / pushNotificationReadState），WS 在线即推、
// 不在线就没了；这里另记一份带游标的日志，断线的客户端凭 Last-Event-ID（或 ?since=）补上。
// 连接表、写出、心跳、收尾与委托事件推送流共用，见 sse_cursor_stream.go。

// 这些是变量而不是常量，只为测试能把时间压短；生产不改它们。
var (
	notificationStreamHeartbeat       = 15 * time.Second
	notificationStreamWriteTimeout    = 30 * time.Second
	notificationStreamMaxLifetime     = time.Hour
	notificationStreamPerAccountLimit = 4
	notificationStreamGlobalLimit     = 1024
)

const (
	notificationStreamVersion = "kite.notification-event.v1"
	notificationStreamPage    = 50
	// notificationStreamCursorExpired —— 游标早于保留窗口，中间有事件已经不在了。连着的流在续传途中
	// 撞上同样的情形时发 end: cursor_expired（同一个词）。
	notificationStreamCursorExpired = sseEndCursorExpired
)

// validNotificationStreamType 限定这条流只会出现的三种帧。日志层也按它拒收——
// 哪天有人把别的帧类型往这里记，写入就失败，而不是悄悄推给只读调用方。
func validNotificationStreamType(eventType string) bool {
	switch wire.Type(eventType) {
	case wire.TypeNotificationNew, wire.TypeNotificationUnread, wire.TypeNotificationRead:
		return true
	default:
		return false
	}
}

// notificationStreamEnvelope 是推送流上的一条事件。payload 是 WS 同名帧的载荷原样。
type notificationStreamEnvelope struct {
	Version   string          `json:"version"`
	Cursor    uint64          `json:"cursor"`
	Type      string          `json:"type"`
	Payload   json.RawMessage `json:"payload"`
	CreatedAt time.Time       `json:"createdAt"`
}

func newNotificationStreamHub() *sseStreamHub {
	return newSSEStreamHub(func() (int, int) { return notificationStreamPerAccountLimit, notificationStreamGlobalLimit })
}

// notificationStreamBeforeRecord 仅供测试：在算完一帧、记进日志之前调用，用来把两次并发刷新
// 的先后顺序摆成最坏情形。生产为 nil。
var notificationStreamBeforeRecord func(owner string, frameType wire.Type)

// notificationStreamLockStripes 是「算计数 + 记流」那把账号锁的分片数：按账号散列取一片，
// 内存有界，不同账号之间基本不互等。
const notificationStreamLockStripes = 64

// lockNotificationStream 取这个账号的记流锁，返回解锁函数。
func (a *App) lockNotificationStream(owner string) func() {
	var hash uint32 = 2166136261
	for index := 0; index < len(owner); index++ {
		hash = (hash ^ uint32(owner[index])) * 16777619
	}
	mu := &a.notificationStreamLocks[hash%notificationStreamLockStripes]
	mu.Lock()
	return mu.Unlock
}

func (a *App) notificationStreamWindow() time.Duration {
	if a.cfg == nil {
		return notificationStreamWindow(0, 0)
	}
	return notificationStreamWindow(a.cfg.NotifyReadRetentionDays, a.cfg.NotifyUnreadRetentionDays)
}

// recordNotificationStream 把一帧记进这个账号的推送流日志，并唤醒它开着的连接。
//
// 只有最近连过推送流的账号才真的写（见 NotificationStreamLog）；dedupeKey 非空时同一件事只记一次。
// 记不进去时 WS 照常推、通知本身照常落库，但推送流的调用方会永远收不到这一帧——
// 所以失败要留一行 Warn，不能静默。调用方持 lockNotificationStream。
func (a *App) recordNotificationStream(ctx context.Context, owner string, frameType wire.Type, dedupeKey string, payload any) error {
	if a.notificationLog == nil || owner == "" || isDevEscapeActor(owner) {
		return nil
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	if hook := notificationStreamBeforeRecord; hook != nil {
		hook(owner, frameType)
	}
	_, recorded, err := a.notificationLog.AppendNotificationStreamEvent(
		ctx, owner, string(frameType), dedupeKey, raw, time.Now().Add(-a.notificationStreamWindow()))
	if err != nil {
		a.log.Warn("通知推送流：记录事件失败", zap.String("account", owner),
			zap.String("type", string(frameType)), zap.Error(err))
		return err
	}
	if recorded {
		a.notificationStreams.notify(owner)
	}
	return nil
}

func (a *App) streamNotifications(c *gin.Context) {
	actor := webActor(c)
	if isDevEscapeActor(actor) {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	identity := Identity{Actor: actor}
	if raw, ok := c.Get("identity"); ok {
		if verified, ok := raw.(Identity); ok {
			identity = verified
		}
	}
	if a.notificationLog == nil || a.notificationStreams == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "event_stream_unavailable"})
		return
	}
	since, present, valid := parseSSECursorHeaderOrQuery(c)
	if !valid {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_cursor"})
		return
	}
	ctx := c.Request.Context()
	if a.notifyCenter != nil && !a.notifyCenter.AdmitStream(c, actor) {
		return
	}
	// 登记「这个账号在用推送流」：从这一刻起它的通知帧才会进日志（没用这条流的账号一行都不写）。
	if err := a.notificationLog.RegisterNotificationStream(ctx, actor, time.Now()); err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "event_stream_unavailable"})
		return
	}
	oldest, head, err := a.notificationLog.NotificationStreamBounds(ctx, actor)
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "event_stream_unavailable"})
		return
	}
	// 起点：没给游标就从**当前位置**起，只推此后的新事件——通知有权威列表（GET /v1/notifications
	// 与 /unread-count），第一次连上把几百条旧帧再灌一遍没有意义；给了游标就从它之后补齐。
	start := head
	if present {
		switch {
		case since > head:
			c.JSON(http.StatusConflict, gin.H{"error": "cursor_ahead"})
			return
		case since < head && (oldest == 0 || since+1 < oldest):
			// 中间有事件已经不在保留窗口里了。静默从最早那条接着推，调用方会以为什么都没漏。
			c.JSON(http.StatusConflict, gin.H{"error": notificationStreamCursorExpired})
			return
		}
		start = since
	}
	// 🔴 先登记、后读库：反过来的话，读完积压到登记之间提交的那条事件，唤醒会落空。
	// 唤醒按账号，连接数按「账号 × 哪个产品的票」计：别的产品连得再多也挤不掉用户自己的那条。
	clientKey := "account"
	if a.delegatedPolicy != nil {
		clientKey = a.delegatedPolicy.NotificationClientKey(identity)
	}
	sub, err := a.notificationStreams.subscribe(actor, sseStreamKey(actor, clientKey))
	if err != nil {
		c.Header("Retry-After", "30")
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": sseAdmissionError(err)})
		return
	}
	defer func() {
		a.notificationStreams.unsubscribe(sub)
		if a.notifyCenter != nil {
			a.notifyCenter.DisconnectWeb(actor)
		}
	}()
	if a.operationHooks().Allowed(ctx, actor) != nil {
		c.JSON(401, gin.H{"error": "unauthorized"})
		return
	}
	if a.notifyCenter != nil {
		if err := a.notifyCenter.PublishAdmissionCounts(c, actor); err != nil {
			a.notifyCenter.WriteNotificationError(c, err)
			return
		}
	}
	// 新分类首次订阅或重连补一条当前计数，确保旧日志回放最后收敛到迁移后的分类。
	if wantsSessionNotifications(c) {
		a.refreshStreamUnread(ctx, actor)
	}
	sseCursorStream{
		hub: a.notificationStreams, sub: sub, cursor: start, expiresAt: identity.ExpiresAt,
		heartbeat: notificationStreamHeartbeat, writeTimeout: notificationStreamWriteTimeout,
		maxLifetime: notificationStreamMaxLifetime, pageSize: notificationStreamPage,
		// ready 告诉调用方这条连接从哪个游标起：没带游标连上来的，据此记下第一个续传点。
		preamble: func(stream sseStreamWriter) error {
			body, _ := json.Marshal(map[string]uint64{"cursor": start})
			return stream.put("id: " + uint64String(start) + "\nevent: ready\ndata: " + string(body) + "\n\n")
		},
		readPage: func(cursor uint64, limit int) ([]sseCursorFrame, error) {
			return a.readNotificationStreamPage(ctx, actor, cursor, limit, wantsSessionNotifications(c))
		},
	}.run(c)
}

// readNotificationStreamPage 读一页并编码成推送流信封。
func (a *App) readNotificationStreamPage(
	ctx context.Context,
	owner string,
	cursor uint64,
	limit int,
	sessionCategories ...bool,
) ([]sseCursorFrame, error) {
	rows, err := a.notificationLog.ListNotificationStreamEvents(ctx, owner, cursor, limit)
	if err != nil {
		return nil, err
	}
	frames := make([]sseCursorFrame, 0, len(rows))
	for _, row := range rows {
		body, err := json.Marshal(notificationStreamEnvelope{
			Version: notificationStreamVersion, Cursor: row.Cursor, Type: row.Type,
			Payload: notificationPayloadView(a.noticeRules, wire.Type(row.Type), row.Payload, len(sessionCategories) > 0 && sessionCategories[0]), CreatedAt: row.CreatedAt,
		})
		if err != nil {
			return nil, err
		}
		frames = append(frames, sseCursorFrame{cursor: row.Cursor, body: body})
	}
	return frames, nil
}

// 订阅恢复只需一个近时快照；30 秒内同账号重连不重复记流/广播。
// 普通 Emit/置读仍立即刷新，不能被此去抖吞掉。
func (a *App) refreshStreamUnread(ctx context.Context, actor string) {
	now := time.Now()
	a.notifySubscribeRefreshMu.Lock()
	if a.notifySubscribeRefreshed == nil {
		a.notifySubscribeRefreshed = map[string]time.Time{}
	}
	if last := a.notifySubscribeRefreshed[actor]; !last.IsZero() && now.Sub(last) < 30*time.Second {
		a.notifySubscribeRefreshMu.Unlock()
		return
	}
	if len(a.notifySubscribeRefreshed) >= 4096 {
		for id, last := range a.notifySubscribeRefreshed {
			if now.Sub(last) >= 30*time.Second {
				delete(a.notifySubscribeRefreshed, id)
			}
		}
	}
	a.notifySubscribeRefreshed[actor] = now
	a.notifySubscribeRefreshMu.Unlock()
	a.RefreshUnread(ctx, actor)
}

func sseAdmissionError(err error) string {
	if errors.Is(err, errSSEStreamClosing) {
		return "stream_shutting_down"
	}
	return "stream_capacity_reached"
}
