package relay

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/lumenlanai/kite/notify"
)

var _ notify.LocalCenterStore = (*mysqlNotifyStore)(nil)

func notifyCategoryFilter(category notify.Category) (string, []any) {
	switch category {
	case "":
		return "", nil
	case notify.CategoryLegacySystem:
		return " AND category IN (?,?)", []any{notify.CategorySystem, notify.CategorySession}
	default:
		return " AND category=?", []any{category}
	}
}

func (s *mysqlNotifyStore) List(ctx context.Context, accountID string, category notify.Category, beforeID string, limit int) ([]notify.Notification, error) {
	if limit <= 0 {
		limit = 50
	}
	filter, categories := notifyCategoryFilter(category)
	args := append([]any{accountID}, categories...)
	query := `SELECT ` + notifCols + ` FROM notify_business_notifications WHERE account_id=?` + filter
	if beforeID != "" {
		var at time.Time
		err := s.pg.db.QueryRowContext(ctx, `SELECT created_at FROM notify_business_notifications WHERE id=? AND account_id=?`+filter,
			append([]any{beforeID}, args...)...).Scan(&at)
		switch {
		case err == nil:
			query += ` AND (created_at<? OR (created_at=? AND id<?))`
			args = append(args, at, at, beforeID)
		case !errors.Is(err, sql.ErrNoRows):
			return nil, err
		}
	}
	return s.scanNotifications(ctx, query+` ORDER BY created_at DESC,id DESC LIMIT ?`, append(args, limit)...)
}

func (s *mysqlNotifyStore) UnreadByAccount(ctx context.Context, accountID string) (notify.Unread, error) {
	out := notify.Unread{ByCategory: make(map[notify.Category]int)}
	rows, err := s.pg.db.QueryContext(ctx, `SELECT category,COUNT(*),MAX(urgent) FROM notify_business_notifications
		WHERE account_id=? AND read_at IS NULL GROUP BY category`, accountID)
	if err != nil {
		return out, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var category notify.Category
		var count int
		var urgent bool
		if err := rows.Scan(&category, &count, &urgent); err != nil {
			return out, err
		}
		out.ByCategory[category] = count
		out.Total += count
		out.Urgent = out.Urgent || urgent
	}
	return out, rows.Err()
}

const markLocalNotifyRead = `UPDATE notify_business_notifications
	SET read_at=UTC_TIMESTAMP(6),notification_read_at=COALESCE(notification_read_at,UTC_TIMESTAMP(6))
	WHERE account_id=? AND read_at IS NULL`

func (s *mysqlNotifyStore) markLocalRead(ctx context.Context, accountID, id string) (bool, error) {
	result, err := s.pg.db.ExecContext(ctx, markLocalNotifyRead+` AND id=?`, accountID, id)
	if err != nil {
		return false, err
	}
	count, err := result.RowsAffected()
	return count > 0, err
}

func (s *mysqlNotifyStore) MarkAllRead(ctx context.Context, accountID string, category notify.Category) (int, error) {
	filter, categories := notifyCategoryFilter(category)
	result, err := s.pg.db.ExecContext(ctx, markLocalNotifyRead+filter, append([]any{accountID}, categories...)...)
	if err != nil {
		return 0, err
	}
	count, err := result.RowsAffected()
	return int(count), err
}

func (s *mysqlNotifyStore) MarkAllReadIDs(ctx context.Context, accountID string, category notify.Category) ([]string, error) {
	tx, err := s.pg.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer rollbackServerTx(tx)
	filter, categories := notifyCategoryFilter(category)
	rows, err := tx.QueryContext(ctx, `SELECT id FROM notify_business_notifications
		WHERE account_id=? AND read_at IS NULL`+filter+` ORDER BY id FOR UPDATE`, append([]any{accountID}, categories...)...)
	if err != nil {
		return nil, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return nil, err
	}
	// Only update the locked rows so the returned IDs exclude concurrent arrivals.
	for start := 0; start < len(ids); start += 750 {
		batch := ids[start:min(start+750, len(ids))]
		args := []any{accountID}
		for _, id := range batch {
			args = append(args, id)
		}
		marks := strings.TrimSuffix(strings.Repeat("?,", len(batch)), ",")
		if _, err := tx.ExecContext(ctx, markLocalNotifyRead+` AND id IN (`+marks+`)`, args...); err != nil {
			return nil, err
		}
	}
	return ids, tx.Commit()
}
