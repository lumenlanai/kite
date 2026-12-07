package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/notify"
	"github.com/lumenlanai/kite/wire"
)

func (h hostNotify) AnnouncementStoreReady() bool { return h.a.notifyStore != nil }

func (h hostNotify) MarkAnnouncementRead(ctx context.Context, owner, id string) error {
	return h.a.notifyStore.MarkAnnouncementRead(ctx, owner, id)
}

func (h hostNotify) PublishAnnouncement(ctx context.Context, input ext.AnnouncementPublication) (string, error) {
	announcement := &notify.Announcement{
		Title: input.Title, Body: input.Body, Audience: notify.Audience(input.Audience),
		StartsAt: input.StartsAt, EndsAt: input.EndsAt, CreatedBy: input.CreatedBy,
	}
	err := h.a.notify.Broadcast(ctx, announcement)
	return announcement.ID, err
}

func (h hostNotify) ResolveNotifyCategory(category, kind string) string {
	return string(h.a.noticeRules.ResolveCategory(notify.Category(category), kind))
}

func (h hostNotify) MarkReadByDedupe(ctx context.Context, owner, key string) (bool, error) {
	if h.a.notifyStore == nil {
		return false, nil
	}
	return h.a.notifyStore.MarkReadByDedupe(ctx, owner, key)
}

func (h hostNotify) Emit(ctx context.Context, in ext.NoticeInput) (*wire.NotificationRecord, bool, error) {
	notice, inserted, err := h.a.notify.Emit(ctx, notify.EmitInput{
		AccountID: in.AccountID, Type: in.Type, Category: notify.Category(in.Category),
		Title: in.Title, Body: in.Body, Payload: in.Payload, ActionState: notify.ActionState(in.ActionState),
		DedupeKey: in.DedupeKey, Urgent: in.Urgent, Read: in.Read,
	})
	if notice == nil {
		return nil, inserted, err
	}
	return notice.Record(), inserted, err
}

func (h hostNotify) ListByTypeSince(ctx context.Context, owner, kind string, since time.Time, limit int) ([]wire.NotificationRecord, error) {
	lister, ok := h.a.notifyStore.(notify.TypeSinceLister)
	if !ok {
		return nil, nil
	}
	notices, err := lister.ListByTypeSince(ctx, owner, kind, since, limit)
	if err != nil {
		return nil, err
	}
	records := make([]wire.NotificationRecord, len(notices))
	for i := range notices {
		records[i] = *notices[i].Record()
	}
	return records, nil
}

func (h hostNotify) NotificationLog() ext.NotificationStreamLog { return h.a.notificationLog }

func (h hostNotify) HasStreamConsumers(owner string) bool {
	streams := h.a.notificationStreams
	if streams == nil {
		return false
	}
	streams.mu.Lock()
	defer streams.mu.Unlock()
	return len(streams.groups[owner]) > 0
}

func (h hostNotify) PublicTarget(kind, id string, payload json.RawMessage) (wire.NotificationTarget, json.RawMessage) {
	target, public := h.a.noticeRules.PublicTarget(kind, id, payload)
	return wire.NotificationTarget(target), public
}

func (h hostNotify) Queue() ext.NotificationQueue { return h.a.notifyForward }

func (h hostNotify) NotifyStore() ext.NoticeStore {
	if store, ok := h.a.notifyStore.(*mysqlNotifyStore); ok && store != nil {
		return hostNoticeStore{store}
	}
	return nil
}

type hostNoticeStore struct{ store *mysqlNotifyStore }

func (h hostNoticeStore) BusinessGet(ctx context.Context, owner, id string) (*wire.NotificationRecord, bool, error) {
	notice, found, err := h.store.BusinessGet(ctx, owner, id)
	if notice == nil {
		return nil, found, err
	}
	return notice.Record(), found, err
}

func (h hostNoticeStore) BusinessByDedupe(ctx context.Context, owner, key string) (*wire.NotificationRecord, bool, error) {
	notice, found, err := h.store.BusinessByDedupe(ctx, owner, key)
	if notice == nil {
		return nil, found, err
	}
	return notice.Record(), found, err
}

func (h hostNoticeStore) InsertBusiness(ctx context.Context, tx *sql.Tx, notice *wire.NotificationRecord) (bool, error) {
	return insertNotifyBusiness(ctx, tx, notify.FromRecord(notice))
}

func (h hostNotify) AudienceMatches(accountID string, audience ext.NoticeAudience) bool {
	return h.a.audienceMatches(accountID, notify.Audience(audience))
}

func (h hostNotify) MatchedAnnouncements(ctx context.Context, accountID string) ([]ext.NoticeAnnouncement, error) {
	announcements, err := h.a.matchedAnnouncements(ctx, accountID)
	if err != nil || announcements == nil {
		return nil, err
	}
	result := make([]ext.NoticeAnnouncement, len(announcements))
	for i, announcement := range announcements {
		result[i] = ext.NoticeAnnouncement{ID: announcement.ID, Title: announcement.Title, Body: announcement.Body,
			StartsAt: announcement.StartsAt, EndsAt: announcement.EndsAt, CreatedAt: announcement.CreatedAt, Read: announcement.Read}
	}
	return result, nil
}

func (h hostNotify) NormalizeNotifyCategory(value string) string {
	return string(h.a.normalizeNotifyCategory(value))
}

func (h hostNotify) NotificationQueryCategory(c *gin.Context) string {
	return string(h.a.notificationQueryCategory(c))
}

func (h hostNotify) PresentLegacyShare(notice *wire.NotificationRecord) {
	domain := notify.FromRecord(notice)
	h.a.presentLegacyShare(domain)
	*notice = *domain.Record()
}

func (hostNotify) NormalizeHistoricalBlockedNotification(notice *wire.NotificationRecord) {
	domain := notify.FromRecord(notice)
	normalizeHistoricalBlockedNotification(domain)
	*notice = *domain.Record()
}

func (h hostNotify) NotifyCenter() ext.HostedNotificationCenter {
	return h.a.notifyCenter
}

func (h hostNotify) PushNotifier() ext.PushDispatcher {
	return h.a.pushNotifier
}

func (h hostNotify) GetNotifications(c *gin.Context) {
	h.a.getNotifications(c)
}

func (h hostNotify) LegacyShareAction(c *gin.Context, actor string, raw json.RawMessage) {
	h.a.legacyShareAction(c, actor, raw)
}

func (h hostNotify) LockNotificationStream(owner string) func() {
	return h.a.lockNotificationStream(owner)
}

func (h hostNotify) NotifyEnabled() bool {
	return h.a.notifyEnabled()
}

func (h hostNotify) PushAttachRequestResolved(owner, id, reason string) {
	h.a.pushAttachRequestResolved(owner, id, reason)
}

func (h hostNotify) PushNotificationReadState(ctx context.Context, accountID string, state wire.NotificationReadState) {
	h.a.pushNotificationReadState(ctx, accountID, state)
}

func (h hostNotify) RecordNotificationStream(ctx context.Context, owner string, frameType wire.Type, dedupeKey string, payload any) error {
	return h.a.recordNotificationStream(ctx, owner, frameType, dedupeKey, payload)
}

func (h hostNotify) NotificationBackfillWait(ctx context.Context, delay time.Duration) error {
	return notificationBackfillWait(ctx, delay)
}

func (h hostNotify) NotificationUnreadView(u wire.NotificationUnread, sessionCategory bool) wire.NotificationUnread {
	return notificationUnreadView(u, sessionCategory)
}

func (h hostNotify) NotifyTransactionRetry(err error) bool {
	return notifyTransactionRetry(err)
}

func (h hostNotify) NotifyUnavailable() error {
	return notifyUnavailable()
}

func (h hostNotify) WantsSessionNotifications(c *gin.Context) bool {
	return wantsSessionNotifications(c)
}

func (h hostNotify) PushAttachPending(owner string, request ext.AttachRequestPending) {
	h.a.pushAttachPending(owner, AttachRequestPending(request))
}

// RefreshUnreadForOnlineWebs 给当前所有在线 web（去重 actor）各推一次未读纠偏（公告广播后用：让在线角标即时更新）。
//
// 开着通知推送流的账号同样算在线：它们也要这一次纠偏。
func (h hostNotify) RefreshUnreadForOnlineWebs(ctx context.Context) {
	seen := map[string]bool{}
	var actors []string
	if h.a.hub != nil {
		actors = append(actors, h.a.hub.WebActors()...)
	}
	actors = append(actors, h.a.notificationStreams.groupNames()...)
	for _, actor := range actors {
		if ext.IsDevEscapeActor(actor) || seen[actor] {
			continue
		}
		seen[actor] = true
		h.RefreshUnread(ctx, actor)
	}
}
