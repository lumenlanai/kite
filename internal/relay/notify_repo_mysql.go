package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/sqlx"
	"github.com/lumenlanai/kite/notify"
)

// mysqlNotifyStore 是 notify.Store 的 MySQL 实现（迁移 0020/0021/0022）。owner 守门在调用方（account_id=actor）。
// 与 mysqlArchiveRepo 同范式：持 *MySQLStore，短上下文逐查。
type mysqlNotifyStore struct {
	announcements          announcementStateSA
	pg                     *MySQLStore
	forward                ext.NotificationForwardStore
	mutateRemote           func(context.Context, string, string, string) (bool, error)
	readRemoteAnnouncement func(context.Context, string, string) error
}

// NewMysqlNotifyStore 构建 MySQL 通知持久层。
func NewMysqlNotifyStore(pg *MySQLStore) *mysqlNotifyStore {
	return &mysqlNotifyStore{pg: pg}
}

var _ notify.Store = (*mysqlNotifyStore)(nil)

func (r *mysqlNotifyStore) NotificationSQLDB() *sql.DB { return r.pg.db }

func (r *mysqlNotifyStore) InstallNotificationForwarder(forward ext.NotificationForwardStore) {
	r.forward = forward
}

func (r *mysqlNotifyStore) InstallNotificationActions(mutate func(context.Context, string, string, string) (bool, error), readAnnouncement func(context.Context, string, string) error) {
	r.mutateRemote, r.readRemoteAnnouncement = mutate, readAnnouncement
}

// dedupeArg 把去重键转可写值：空 → SQL NULL（不参与 UNIQUE 去重，允许多条）；非空 → 原值。
func dedupeArg(key string) interface{} {
	if key == "" {
		return nil
	}
	return key
}

// Insert 落一条通知。dedupeKey 非空走 INSERT ... ON DUPLICATE KEY UPDATE id=id 幂等（RowsAffected 判新插 / 命中）。
func (r *mysqlNotifyStore) Insert(ctx context.Context, n *notify.Notification) (bool, error) {
	// DATETIME(6) rounds to microseconds. Round before both the row write and the
	// forwarded payload so legacyCreatedAt equals what the business table reads back.
	n.CreatedAt = n.CreatedAt.UTC().Round(time.Microsecond)
	for attempt := 0; ; attempt++ {
		changed, err := r.insertOnce(ctx, n)
		if !notifyTransactionRetry(err) || attempt >= 2 {
			return changed, err
		}
		if err := notificationBackfillWait(ctx, time.Duration(attempt+1)*10*time.Millisecond); err != nil {
			return false, err
		}
	}
}
func (r *mysqlNotifyStore) insertOnce(ctx context.Context, n *notify.Notification) (bool, error) {
	if r.forward == nil {
		// 本站业务通知直接落库；装有转发器时由它在同一事务写入通知和出站队列。
		tx, err := r.pg.db.BeginTx(ctx, nil)
		if err != nil {
			return false, err
		}
		defer func() { _ = tx.Rollback() }()
		added, err := insertNotifyBusiness(ctx, tx, n)
		if err != nil {
			return false, err
		}
		return added, tx.Commit()
	}
	return r.forward.InsertNotify(ctx, n.Record())
}

// bodyArg 空 body 写 NULL（与列 NULL 一致；非空写原值）。
func bodyArg(s string) interface{} {
	if s == "" {
		return nil
	}
	return s
}

// jsonArg 把 RawMessage 转可写值（空 → NULL）。
func jsonArg(raw json.RawMessage) interface{} {
	if len(raw) == 0 {
		return nil
	}
	return []byte(raw)
}

func scanNotification(rows interface {
	Scan(...interface{}) error
}) (notify.Notification, error) {
	var (
		n        notify.Notification
		cat      string
		actState string
		urgent   int
		body     sql.NullString
		payload  []byte
		dedupe   sql.NullString
		readAt   sql.NullTime
	)
	if err := rows.Scan(&n.ID, &n.AccountID, &n.Type, &cat, &n.Title, &body, &payload,
		&actState, &urgent, &dedupe, &readAt, &n.CreatedAt); err != nil {
		return n, err
	}
	n.Category = notify.Category(cat)
	n.ActionState = notify.ActionState(actState)
	n.Urgent = urgent != 0
	if body.Valid {
		n.Body = body.String
	}
	if len(payload) > 0 {
		n.Payload = json.RawMessage(payload)
	}
	if dedupe.Valid {
		n.DedupeKey = dedupe.String
	}
	n.ReadAt = sqlx.NullTimePtr(readAt)
	return n, nil
}

const notifCols = `id, account_id, type, category, title, body, payload, action_state, urgent, dedupe_key, read_at, created_at`

// Get 取云鸢自己产生的业务通知（权威事实在业务通知表）。
func (r *mysqlNotifyStore) Get(ctx context.Context, accountID, id string) (*notify.Notification, bool, error) {
	return r.BusinessGet(ctx, accountID, id)
}

func (r *mysqlNotifyStore) MarkRead(ctx context.Context, accountID, id string) (bool, error) {
	if r.mutateRemote != nil {
		return r.mutateRemote(ctx, accountID, id, "read")
	}
	return r.markLocalRead(ctx, accountID, id)
}

// SetActionState 只把处理结果（接受 / 忽略）同步给平台；其它取值没有对应的平台动作。
func (r *mysqlNotifyStore) SetActionState(ctx context.Context, accountID, id string, st notify.ActionState) (bool, error) {
	if st != notify.ActionAccepted && st != notify.ActionDismissed {
		return false, nil
	}
	if r.mutateRemote == nil {
		return false, errNotifyMutationUnavailable
	}
	return r.mutateRemote(ctx, accountID, id, "handle")
}

var errNotifyMutationUnavailable = errors.New("notify.unavailable")

func (r *mysqlNotifyStore) SetActionStateIf(ctx context.Context, accountID, id string, from, to notify.ActionState) (bool, error) {
	return r.SetActionState(ctx, accountID, id, to)
}

func (r *mysqlNotifyStore) MarkReadByDedupe(ctx context.Context, accountID, dedupeKey string) (bool, error) {
	n, found, err := r.BusinessByDedupe(ctx, accountID, dedupeKey)
	if err != nil || !found {
		return false, err
	}
	return r.queueBusinessRead(ctx, n)
}

// UpdatePendingContent 就地改一条还没处理的通知的正文与 payload。
func (r *mysqlNotifyStore) UpdatePendingContent(ctx context.Context, accountID, id, body string, payload json.RawMessage) (bool, error) {
	res, err := r.pg.db.ExecContext(ctx, `UPDATE notify_business_notifications SET body=?,payload=? WHERE account_id=? AND id=? AND action_state='pending'`, bodyArg(body), jsonArg(payload), accountID, id)
	if err != nil {
		return false, err
	}
	changed, err := res.RowsAffected()
	return changed > 0, err
}

// ListPending 列某账号某类型里 action_state=pending 的业务通知，新的在前。
func (r *mysqlNotifyStore) ListPending(ctx context.Context, accountID, typ string, limit int) ([]notify.Notification, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	return r.businessPending(ctx, accountID, typ, limit)
}

// ListByTypeSince 列某账号某类型里 created_at 不早于 since 的业务通知，新的在前。
// 只按类型取，不受分类列表第一页限制。
func (r *mysqlNotifyStore) ListByTypeSince(ctx context.Context, accountID, typ string, since time.Time, limit int) ([]notify.Notification, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	q := `SELECT ` + notifCols + ` FROM notify_business_notifications WHERE account_id=? AND type=? AND created_at>=? ORDER BY created_at DESC, id DESC LIMIT ?`
	return r.scanNotifications(ctx, q, accountID, typ, since.UTC(), limit)
}

// ListHandled 列某账号某类型里已处理（接受 / 忽略）的业务通知，处理时间新的在前。
// 受通知保留期限制：过了保留期被清掉的不会出现。
func (r *mysqlNotifyStore) ListHandled(ctx context.Context, accountID, typ string, limit int) ([]notify.Notification, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	q := `SELECT ` + notifCols + ` FROM notify_business_notifications WHERE account_id=? AND type=? AND action_state IN (?,?) ORDER BY COALESCE(read_at, created_at) DESC, id DESC LIMIT ?`
	return r.scanNotifications(ctx, q, accountID, typ, string(notify.ActionAccepted), string(notify.ActionDismissed), limit)
}

func (r *mysqlNotifyStore) scanNotifications(ctx context.Context, q string, args ...any) ([]notify.Notification, error) {
	rows, err := r.pg.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []notify.Notification{}
	for rows.Next() {
		n, err := scanNotification(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

func (r *mysqlNotifyStore) IsReadByDedupe(ctx context.Context, accountID, dedupeKey string) (bool, error) {
	n, found, err := r.BusinessByDedupe(ctx, accountID, dedupeKey)
	if err != nil || !found {
		return false, err
	}
	return n.ReadAt != nil, nil
}

func (r *mysqlNotifyStore) AnnouncementReadSet(ctx context.Context, accountID string) (map[string]bool, error) {
	rows, err := r.pg.db.QueryContext(ctx, `SELECT announcement_id FROM announcement_reads WHERE account_id=?`, accountID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := make(map[string]bool)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = true
	}
	return out, rows.Err()
}

func (r *mysqlNotifyStore) MarkAnnouncementRead(ctx context.Context, accountID, announcementID string) error {
	if r.readRemoteAnnouncement != nil {
		return r.readRemoteAnnouncement(ctx, accountID, announcementID)
	}
	return errNotifyMutationUnavailable
}

// PurgeExpired retains TTL cleanup of legacy notifications until the session
// category backfill and rollback readers are retired. New business facts live in
// notify_business_notifications; see the notification retirement evidence.
func (r *mysqlNotifyStore) PurgeExpired(ctx context.Context, readBefore, unreadBefore time.Time) (int64, error) {
	var business int64
	if r.forward != nil {
		var err error
		business, err = r.forward.PurgeBusiness(ctx, readBefore, unreadBefore)
		if err != nil {
			return business, err
		}
	}
	// 已读且 read_at < readBefore，或未读且 created_at < unreadBefore → 物删（不删未到期数据，红线）。
	res, err := r.pg.db.ExecContext(ctx,
		`DELETE FROM notifications WHERE (read_at IS NOT NULL AND read_at < ?) OR (read_at IS NULL AND created_at < ?)`,
		readBefore, unreadBefore)
	if err != nil {
		return 0, err
	}
	count, err := res.RowsAffected()
	return business + count, err
}
