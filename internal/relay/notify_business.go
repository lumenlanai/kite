package relay

import (
	"context"
	"database/sql"

	"github.com/lumenlanai/kite/notify"
)

func insertNotifyBusiness(ctx context.Context, tx *sql.Tx, n *notify.Notification) (bool, error) {
	res, err := tx.ExecContext(ctx, `INSERT INTO notify_business_notifications(id,account_id,type,category,title,body,payload,action_state,urgent,dedupe_key,read_at,created_at,notification_read_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?) ON DUPLICATE KEY UPDATE id=id`, n.ID, n.AccountID, n.Type, n.Category, n.Title, bodyArg(n.Body), jsonArg(n.Payload), n.ActionState, n.Urgent, dedupeArg(n.DedupeKey), n.ReadAt, n.CreatedAt, n.ReadAt)
	if err != nil {
		return false, err
	}
	added, err := res.RowsAffected()
	return added == 1, err
}
func (r *mysqlNotifyStore) BusinessGet(ctx context.Context, actor, id string) (*notify.Notification, bool, error) {
	n, err := scanNotification(r.pg.db.QueryRowContext(ctx, `SELECT `+notifCols+` FROM notify_business_notifications WHERE account_id=? AND id=?`, actor, id))
	if err == sql.ErrNoRows {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return &n, true, nil
}
func (r *mysqlNotifyStore) BusinessByDedupe(ctx context.Context, actor, key string) (*notify.Notification, bool, error) {
	n, err := scanNotification(r.pg.db.QueryRowContext(ctx, `SELECT `+notifCols+` FROM notify_business_notifications WHERE account_id=? AND dedupe_key=?`, actor, key))
	if err == sql.ErrNoRows {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return &n, true, nil
}
func (r *mysqlNotifyStore) businessPending(ctx context.Context, actor, typ string, limit int) ([]notify.Notification, error) {
	rows, err := r.pg.db.QueryContext(ctx, `SELECT `+notifCols+` FROM notify_business_notifications WHERE account_id=? AND type=? AND action_state='pending' ORDER BY created_at DESC,id DESC LIMIT ?`, actor, typ, limit)
	if err != nil {
		return nil, err
	}
	out := []notify.Notification{}
	for rows.Next() {
		n, e := scanNotification(rows)
		if e != nil {
			_ = rows.Close()
			return nil, e
		}
		out = append(out, n)
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return nil, err
	}
	return out, nil
}
func (r *mysqlNotifyStore) queueBusinessRead(ctx context.Context, n *notify.Notification) (bool, error) {
	tx, err := r.pg.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx, `UPDATE notify_business_notifications SET read_at=UTC_TIMESTAMP(6),notification_read_at=COALESCE(notification_read_at,UTC_TIMESTAMP(6)) WHERE account_id=? AND id=? AND read_at IS NULL`, n.AccountID, n.ID)
	if err != nil {
		return false, err
	}
	changed, _ := res.RowsAffected()
	if changed == 0 {
		return false, nil
	}
	if r.forward == nil {
		return true, tx.Commit()
	}
	if err = r.forward.QueueRead(ctx, tx, n.AccountID, []string{n.ID}, false); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	r.forward.Wake()
	return true, nil
}

func (a *App) getDelegateDebugAsk(ctx context.Context, actor, id string) (*notify.Notification, bool, error) {
	// Business facts are authoritative locally; memory-backed fixtures hold them synchronously too.
	return a.notifyStore.Get(ctx, actor, id)
}
